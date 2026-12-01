// Package nodecompat reproduces the parts of Node.js the godbot command line's
// output depended on when it was bin/godbot.mjs: util.parseArgs (strict mode)
// and the wording of fs errors. The Go commands keep the JS commands' flags,
// output and exit codes (plan P4.5), including the text of a usage error.
package nodecompat

//lint:file-ignore ST1005 errors keep Node's messages, which the command prints

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Option is one util.parseArgs option.
type Option struct {
	// String takes a value; otherwise the option is boolean.
	String   bool
	Multiple bool
	Default  *string
}

// Values are the parsed options: a string option's value (the last one given), a
// multiple option's values, a boolean's presence.
type Values struct {
	Strings  map[string]string
	Lists    map[string][]string
	Booleans map[string]bool
}

// Str returns a string option and whether it was given (or defaulted).
func (v Values) Str(name string) (string, bool) {
	s, ok := v.Strings[name]
	return s, ok
}

// ParseArgs is util.parseArgs({args, options, strict: true, allowPositionals}).
// The errors carry Node's messages.
func ParseArgs(args []string, options map[string]Option, allowPositionals bool) (Values, []string, error) {
	type token struct {
		option   bool
		name     string
		raw      string
		value    *string
		inlined  bool
		position string
	}
	var tokens []token
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			for _, rest := range args[i+1:] {
				tokens = append(tokens, token{position: rest})
			}
			i = len(args)
		case len(arg) > 1 && arg[0] == '-' && arg[1] != '-':
			// No short options are defined: the first letter is unknown.
			r := []rune(arg[1:])[0]
			tokens = append(tokens, token{option: true, name: string(r), raw: "-" + string(r)})
		case len(arg) > 2 && arg[:2] == "--":
			eq := -1
			for j := 3; j < len(arg); j++ {
				if arg[j] == '=' {
					eq = j
					break
				}
			}
			if eq >= 0 {
				value := arg[eq+1:]
				tokens = append(tokens, token{option: true, name: arg[2:eq], raw: arg[:eq], value: &value, inlined: true})
				continue
			}
			t := token{option: true, name: arg[2:], raw: arg}
			if spec, ok := options[t.name]; ok && spec.String && i+1 < len(args) {
				value := args[i+1]
				t.value = &value
				i++
			}
			tokens = append(tokens, t)
		default:
			tokens = append(tokens, token{position: arg})
		}
	}
	values := Values{Strings: map[string]string{}, Lists: map[string][]string{}, Booleans: map[string]bool{}}
	var positionals []string
	for _, t := range tokens {
		if !t.option {
			if !allowPositionals {
				return values, nil, fmt.Errorf("Unexpected argument '%s'. This command does not take positional arguments", t.position)
			}
			positionals = append(positionals, t.position)
			continue
		}
		spec, ok := options[t.name]
		if !ok {
			if allowPositionals {
				return values, nil, fmt.Errorf("Unknown option '%s'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- \"%s\"", t.raw, t.raw)
			}
			return values, nil, fmt.Errorf("Unknown option '%s'", t.raw)
		}
		if spec.String {
			if t.value == nil {
				return values, nil, fmt.Errorf("Option '--%s <value>' argument missing", t.name)
			}
			if !t.inlined && len(*t.value) > 1 && (*t.value)[0] == '-' {
				return values, nil, fmt.Errorf("Option '--%s' argument is ambiguous.\nDid you forget to specify the option argument for '--%s'?\nTo specify an option argument starting with a dash use '--%s=-XYZ'.", t.name, t.name, t.name)
			}
			if spec.Multiple {
				values.Lists[t.name] = append(values.Lists[t.name], *t.value)
			} else {
				values.Strings[t.name] = *t.value
			}
			continue
		}
		if t.value != nil {
			return values, nil, fmt.Errorf("Option '--%s' does not take an argument", t.name)
		}
		values.Booleans[t.name] = true
	}
	for name, spec := range options {
		if spec.Default != nil {
			if _, ok := values.Strings[name]; !ok {
				values.Strings[name] = *spec.Default
			}
		}
	}
	return values, positionals, nil
}

// FSError words a failed file system call as Node's fs does
// ("ENOENT: no such file or directory, open '/path'").
func FSError(err error, syscallName, path string) error {
	if err == nil {
		return nil
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return fmt.Errorf("%s: %s, %s '%s'", syscallName, pathErr.Err.Error(), syscallName, path)
		}
		return err
	}
	code, text := errnoText(errno)
	if syscallName == "read" {
		return fmt.Errorf("%s: %s, read", code, text)
	}
	return fmt.Errorf("%s: %s, %s '%s'", code, text, syscallName, path)
}

func errnoText(errno syscall.Errno) (string, string) {
	switch errno {
	case syscall.ENOENT:
		return "ENOENT", "no such file or directory"
	case syscall.EACCES:
		return "EACCES", "permission denied"
	case syscall.EISDIR:
		return "EISDIR", "illegal operation on a directory"
	case syscall.EEXIST:
		return "EEXIST", "file already exists"
	case syscall.ENOTDIR:
		return "ENOTDIR", "not a directory"
	case syscall.ELOOP:
		return "ELOOP", "too many symbolic links encountered"
	case syscall.EPERM:
		return "EPERM", "operation not permitted"
	case syscall.ENOSPC:
		return "ENOSPC", "no space left on device"
	case syscall.EROFS:
		return "EROFS", "read-only file system"
	}
	return "E" + fmt.Sprint(int(errno)), errno.Error()
}

// ReadFile is fs.readFileSync: a directory fails on read (EISDIR) as in Node.
func ReadFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return data, nil
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == syscall.EISDIR {
		return nil, FSError(err, "read", path)
	}
	return nil, FSError(err, "open", path)
}

// Realpath is fs.realpathSync: a missing component fails as the lstat of the
// first path that does not exist.
func Realpath(path string) (string, error) {
	resolved, err := realpath(path)
	if err == nil {
		return resolved, nil
	}
	// Node walks the path one component at a time and reports the lstat that failed.
	probe := path
	for {
		if _, statErr := os.Lstat(probe); statErr == nil {
			break
		}
		parent := parentOf(probe)
		if parent == probe {
			break
		}
		if _, statErr := os.Lstat(parent); statErr == nil {
			break
		}
		probe = parent
	}
	return "", FSError(err, "lstat", probe)
}

func parentOf(path string) string {
	for i := len(path) - 1; i > 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return "/"
}

func realpath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}
