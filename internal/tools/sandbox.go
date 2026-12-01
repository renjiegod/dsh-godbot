package tools

// The file sandbox (contracts/semantics/approvals.md §1.3–§1.4,
// dsh-sandbox, dsh-sandbox-local profiles.ts). A mode says where a call may
// write: read-only nowhere, workspace-write under the session's workspace, its
// extra roots and the temporary areas, danger-full-access anywhere. Shell
// commands run under an OS profile when a runner is present (macOS Seatbelt via
// sandbox-exec, Linux bwrap); the file tools check the same roots in process. A
// call may ask once for a strictly wider mode (sandbox_permissions plus a
// justification); the grant is for that call only.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Sandbox escalation error codes (dsh-sandbox escalation.ts).
const (
	CodeEscalationInvalid     = "SANDBOX_ESCALATION_INVALID_ARGUMENT"
	CodeEscalationRejected    = "SANDBOX_ESCALATION_REJECTED"
	CodeEscalationCancelled   = "SANDBOX_ESCALATION_CANCELLED"
	CodeEscalationUnavailable = "SANDBOX_ESCALATION_UNAVAILABLE"
	CodeSandboxDenied         = "SANDBOX_DENIED"
)

// SandboxPolicy is one call's file-effect policy.
type SandboxPolicy struct {
	Mode          SandboxMode
	WorkspaceRoot string
	// ExtraRoots are further directories workspace-write may write under.
	ExtraRoots []string
}

// canonical resolves symlinks (/tmp is /private/tmp on macOS); a path that does
// not resolve keeps its spelling.
func canonical(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// WorkspaceRoots are the workspace-owned writable roots (workspaceWritableRoots).
func (p SandboxPolicy) WorkspaceRoots() []string {
	if p.Mode != WorkspaceWrite {
		return nil
	}
	var out []string
	for _, root := range append([]string{p.WorkspaceRoot}, p.ExtraRoots...) {
		if root == "" {
			continue
		}
		if c := canonical(root); !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// WritableRoots are every root a confined call may write under (writableRoots):
// the workspace roots, /tmp and the user's temporary directory.
func (p SandboxPolicy) WritableRoots() []string {
	if p.Mode != WorkspaceWrite {
		return nil
	}
	out := p.WorkspaceRoots()
	for _, temp := range []string{"/tmp", os.TempDir()} {
		if c := canonical(temp); !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// Writable reports whether the in-process fence lets a file tool write path.
func (p SandboxPolicy) Writable(path string) bool {
	switch p.Mode {
	case DangerFullAccess, "":
		return true
	case ReadOnly:
		return false
	}
	target := canonicalParent(path)
	for _, root := range p.WritableRoots() {
		if target == root || strings.HasPrefix(target, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// canonicalParent resolves the deepest existing ancestor of a path that may not
// exist yet and keeps the rest as written.
func canonicalParent(path string) string {
	path = filepath.Clean(path)
	rest := []string{}
	for dir := path; ; dir = filepath.Dir(dir) {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...)
		}
		if filepath.Dir(dir) == dir {
			return path
		}
		rest = append([]string{filepath.Base(dir)}, rest...)
	}
}

func sbplString(path string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(path, `\`, `\\`), `"`, `\"`) + `"`
}

// SeatbeltArgs are sandbox-exec's arguments for a policy (seatbeltProfileArgs).
func SeatbeltArgs(p SandboxPolicy) []string {
	forms := []string{"(version 1)", "(allow default)", "(deny file-write*)", "(allow file-write* (literal " + sbplString("/dev/null") + "))"}
	if roots := p.WritableRoots(); len(roots) > 0 {
		parts := make([]string, len(roots))
		for i, root := range roots {
			parts[i] = "(subpath " + sbplString(root) + ")"
		}
		forms = append(forms, "(allow file-write* "+strings.Join(parts, " ")+")")
	}
	return []string{"-p", strings.Join(forms, " ")}
}

// BwrapArgs are bwrap's arguments for a policy (bwrapProfileArgs).
func BwrapArgs(p SandboxPolicy) []string {
	args := []string{"--ro-bind", "/", "/", "--dev", "/dev", "--unshare-pid", "--proc", "/proc", "--die-with-parent"}
	if p.Mode == WorkspaceWrite {
		args = append(args, "--tmpfs", "/tmp")
		for _, root := range p.WorkspaceRoots() {
			args = append(args, "--bind", root, root)
		}
	}
	return args
}

// SandboxRunner confines a command for a policy.
type SandboxRunner struct {
	// Name is "seatbelt", "bwrap" or "" (no confinement).
	Name string
	// Path is the runner's executable.
	Path string
}

// Wrap returns the argv that runs argv under policy; danger-full-access and a
// missing runner run it as it is.
func (r SandboxRunner) Wrap(p SandboxPolicy, argv []string) []string {
	if p.Mode == DangerFullAccess || p.Mode == "" {
		return argv
	}
	switch r.Name {
	case "seatbelt":
		return append(append(append([]string{r.Path}, SeatbeltArgs(p)...), "--"), argv...)
	case "bwrap":
		return append(append(append([]string{r.Path}, BwrapArgs(p)...), "--"), argv...)
	}
	return argv
}

// Enforcement is how strongly commands are confined: "full" or "none".
func (r SandboxRunner) Enforcement() string {
	if r.Name == "" {
		return "none"
	}
	return "full"
}

// DeniedSignature is the text a runner's denial leaves on stderr.
func (r SandboxRunner) DeniedSignature() string {
	switch r.Name {
	case "seatbelt":
		return "operation not permitted"
	case "bwrap":
		return "read-only file system"
	}
	return ""
}

// DetectRunner finds the platform's runner and proves it can enforce a
// read-only profile by running `true` under it (defaultProbeSeatbelt,
// defaultProbeBwrap); none is found where the tool is missing or refuses.
func DetectRunner() SandboxRunner {
	var candidate SandboxRunner
	switch runtime.GOOS {
	case "darwin":
		path, err := exec.LookPath("sandbox-exec")
		if err != nil {
			return SandboxRunner{}
		}
		candidate = SandboxRunner{Name: "seatbelt", Path: path}
	case "linux":
		path, err := exec.LookPath("bwrap")
		if err != nil {
			return SandboxRunner{}
		}
		candidate = SandboxRunner{Name: "bwrap", Path: path}
	default:
		return SandboxRunner{}
	}
	truePath, err := exec.LookPath("true")
	if err != nil {
		return SandboxRunner{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	argv := candidate.Wrap(SandboxPolicy{Mode: ReadOnly, WorkspaceRoot: "/"}, []string{truePath})
	if exec.CommandContext(ctx, argv[0], argv[1:]...).Run() != nil {
		return SandboxRunner{}
	}
	return candidate
}

// wider is the strictly-wider table (WIDER_MODES).
var wider = map[SandboxMode][]SandboxMode{
	ReadOnly:       {WorkspaceWrite, DangerFullAccess},
	WorkspaceWrite: {DangerFullAccess},
}

// Escalate resolves a call's sandbox_permissions (approveEscalation): the same
// mode needs nothing, a strictly wider one needs an approval and holds for this
// call only. subject is "command" for bash, "operation" for the file tools.
func Escalate(ctx context.Context, requested, effective SandboxMode, justification, subject string, approve ask) (SandboxMode, error) {
	if requested == effective {
		return effective, nil
	}
	if !slices.Contains(wider[effective], requested) {
		return "", toolError("SandboxEscalationError", CodeEscalationInvalid,
			fmt.Sprintf("sandbox escalation to %q is not strictly wider than this call's current %q mode", requested, effective))
	}
	if approve == nil {
		return "", toolError("SandboxEscalationError", CodeEscalationUnavailable,
			fmt.Sprintf("sandbox escalation to %q requires approval, but no approval service is composed", requested))
	}
	outcome, err := approve(ctx, fmt.Sprintf("escalate sandbox to %s: %s", requested, justification))
	if err != nil {
		return "", err
	}
	switch outcome {
	case AllowedOnce:
		return requested, nil
	case Rejected:
		return "", toolError("SandboxEscalationError", CodeEscalationRejected,
			fmt.Sprintf("the user rejected escalating this %s to %q; it stays denied, so stop and explain instead of working around it", subject, requested))
	case Cancelled:
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		return "", toolError("SandboxEscalationError", CodeEscalationCancelled, fmt.Sprintf("approval for escalating to %q was cancelled", requested))
	}
	return "", toolError("SandboxEscalationError", CodeEscalationUnavailable,
		fmt.Sprintf("sandbox escalation to %q requires approval, but no approval channel is available", requested))
}

// validateEscalation checks the pairing a schema cannot say: sandbox_permissions
// and justification come together.
func validateEscalation(permissions, justification string) error {
	if (permissions == "") != (strings.TrimSpace(justification) == "") {
		return argsError([]string{"sandbox_permissions and justification must be given together"})
	}
	if permissions != "" && !SandboxMode(permissions).Valid() {
		return argsError([]string{fmt.Sprintf("unknown sandbox mode %q", permissions)})
	}
	return nil
}

// sandboxDenialMarker is the line a denied operation adds to its result.
func sandboxDenialMarker(mode SandboxMode) string {
	return fmt.Sprintf("[sandbox: file access denied under %s mode]", mode)
}

// escalationHint follows a denial marker when escalation is advertised.
func escalationHint(subject string) string {
	return "[sandbox: escalation available — retry this exact " + subject + " once with sandbox_permissions (the narrowest wider mode that suffices) + justification; the approval prompt asks the user]"
}
