package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	ownerLabel   = "io.godbot.browser-owner"
	profileLabel = "io.godbot.browser-profile"
	namePrefix   = "godbot-browser-"
)

type ContainerConfig struct {
	Image string
}

type docker struct {
	command, endpoint string
}

func localDocker(ctx context.Context) (docker, error) {
	command, err := exec.LookPath("docker")
	if err != nil {
		return docker{}, errors.New("找不到本机 Docker")
	}
	selected := docker{command: command}
	endpoint := os.Getenv("DOCKER_HOST")
	if endpoint == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		name, err := selected.run(ctx, "context", "show")
		if err != nil {
			return docker{}, err
		}
		endpoint, err = selected.run(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", name)
		if err != nil {
			return docker{}, err
		}
	}
	addr, err := url.Parse(endpoint)
	if err != nil || addr.Scheme != "unix" || addr.Host != "" || addr.User != nil ||
		addr.RawQuery != "" || addr.Fragment != "" || !filepath.IsAbs(addr.Path) {
		return docker{}, errors.New("容器浏览器需要本机 Docker Unix socket")
	}
	selected.endpoint = endpoint
	return selected, nil
}

func (d docker) process(ctx context.Context, args ...string) *exec.Cmd {
	env := browserEnvironment(os.Environ())
	if config := os.Getenv("DOCKER_CONFIG"); filepath.IsAbs(config) {
		env = append(env, "DOCKER_CONFIG="+config)
	}
	if d.endpoint == "" {
		// Environment overrides are used for local context discovery only.
		if selection := os.Getenv("DOCKER_CONTEXT"); selection != "" {
			env = append(env, "DOCKER_CONTEXT="+selection)
		}
	} else {
		args = append([]string{"--host", d.endpoint}, args...)
	}
	cmd := exec.CommandContext(ctx, d.command, args...)
	cmd.Env = env
	cmd.WaitDelay = time.Second
	return cmd
}

func (d docker) run(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := d.process(ctx, args...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

type containerIdentity struct {
	owner, profile, name string
}

func identity(home, botID string) containerIdentity {
	profile := fmt.Sprintf("%x", sha256.Sum256([]byte(home)))
	owner := fmt.Sprintf("%x", sha256.Sum256([]byte(home+"\x00"+botID)))
	return containerIdentity{owner: owner, profile: profile, name: namePrefix + owner[:24]}
}

func looksLikeID(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}

type ownership struct {
	ID, Name, Owner, Profile string
}

func (d docker) inspect(ctx context.Context, kind, ref string) (ownership, error) {
	labels := ".Config.Labels"
	id := ".Id"
	if kind == "volume" {
		labels, id = ".Labels", ".Name"
	}
	format := fmt.Sprintf(`{{json %s}} {{json .Name}} {{json (index %s %q)}} {{json (index %s %q)}}`, id, labels, ownerLabel, labels, profileLabel)
	raw, err := d.run(ctx, kind, "inspect", "--format", format, ref)
	if err != nil {
		var process *exec.ExitError
		if errors.As(err, &process) {
			msg := strings.ToLower(string(process.Stderr))
			if strings.Contains(msg, "no such "+kind) || strings.Contains(msg, "no such object") {
				return ownership{}, nil
			}
		}
		return ownership{}, fmt.Errorf("查看浏览器 Docker %s 失败: %w", kind, err)
	}
	reader := json.NewDecoder(strings.NewReader(raw))
	var got ownership
	for _, target := range []*string{&got.ID, &got.Name, &got.Owner, &got.Profile} {
		if err := reader.Decode(target); err != nil {
			return ownership{}, errors.New("浏览器 Docker 资源记录无效")
		}
	}
	got.Name = strings.TrimPrefix(got.Name, "/")
	return got, nil
}

func (id containerIdentity) check(got ownership, kind string) error {
	if got.Name != id.name || got.Owner != id.owner ||
		(got.Profile != id.profile && (kind != "volume" || got.Profile != "")) {
		return errors.New("浏览器 Docker 资源名称已被其他工作区占用")
	}
	return nil
}

func (d docker) ensureVolume(ctx context.Context, id containerIdentity) error {
	got, err := d.inspect(ctx, "volume", id.name)
	if err != nil {
		return err
	}
	if got.ID == "" {
		if _, err := d.run(ctx, "volume", "create", "--label", ownerLabel+"="+id.owner,
			"--label", profileLabel+"="+id.profile, id.name); err != nil {
			return fmt.Errorf("创建浏览器数据卷失败: %w", err)
		}
		got, err = d.inspect(ctx, "volume", id.name)
		if err != nil {
			return err
		}
	}
	return id.check(got, "volume")
}

func (d docker) stop(ctx context.Context, id containerIdentity, ref string) error {
	got, err := d.inspect(ctx, "container", ref)
	if err != nil || got.ID == "" {
		return err
	}
	if err := id.check(got, "container"); err != nil {
		return err
	}
	if !looksLikeID(got.ID) {
		return errors.New("浏览器 Docker 容器编号无效")
	}
	if _, err := d.run(ctx, "stop", "-t", "5", got.ID); err != nil {
		return fmt.Errorf("停止浏览器容器失败: %w", err)
	}
	if _, err := d.run(ctx, "rm", got.ID); err != nil {
		return fmt.Errorf("清理浏览器容器失败: %w", err)
	}
	return nil
}

// RecoverContainers releases only containers owned by this workspace and
// keeps their profile volumes.
func RecoverContainers(ctx context.Context, home string) error {
	d, err := localDocker(ctx)
	if err != nil {
		return err
	}
	profile := identity(home, "").profile
	rows, err := d.run(ctx, "ps", "-a", "--no-trunc", "--filter", "label="+profileLabel+"="+profile, "--format", "{{.ID}}")
	if err != nil {
		return err
	}
	for _, ref := range strings.Fields(rows) {
		if !looksLikeID(ref) {
			return errors.New("浏览器 Docker 容器编号无效")
		}
		got, err := d.inspect(ctx, "container", ref)
		if err != nil {
			return err
		}
		if !looksLikeID(got.Owner) || got.Name != namePrefix+got.Owner[:24] || got.Profile != profile {
			continue
		}
		if err := d.stop(ctx, containerIdentity{owner: got.Owner, profile: profile, name: got.Name}, ref); err != nil {
			return err
		}
	}
	return nil
}

// RemoveContainerVolume removes only the named Bot's owned container and volume.
func RemoveContainerVolume(ctx context.Context, home, botID string) error {
	d, err := localDocker(ctx)
	if err != nil {
		return err
	}
	id := identity(home, botID)
	if err := d.stop(ctx, id, id.name); err != nil {
		return err
	}
	got, err := d.inspect(ctx, "volume", id.name)
	if err != nil || got.ID == "" {
		return err
	}
	if err := id.check(got, "volume"); err != nil {
		return err
	}
	_, err = d.run(ctx, "volume", "rm", id.name)
	return err
}

type Container struct {
	Chromium   *Chromium
	ResourceID string
	docker     docker
	identity   containerIdentity
	instance   string
}

// LaunchContainer opens Chromium inside a dedicated local Docker environment.
func LaunchContainer(ctx context.Context, config ContainerConfig, home, botID string) (*Container, error) {
	if config.Image == "" || strings.HasPrefix(config.Image, "-") || strings.ContainsAny(config.Image, " \t\r\n") {
		return nil, errors.New("请先配置专用 Godbot 浏览器镜像")
	}
	d, err := localDocker(ctx)
	if err != nil {
		return nil, err
	}
	id := identity(home, botID)
	if err := d.ensureVolume(ctx, id); err != nil {
		return nil, err
	}
	if err := d.stop(ctx, id, id.name); err != nil {
		return nil, err
	}
	instance, err := d.run(ctx, "run", "--pull=never", "-d", "--init", "--name", id.name, "--hostname", id.name,
		"--label", ownerLabel+"="+id.owner, "--label", profileLabel+"="+id.profile,
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=256", "--shm-size=256m", "--memory=1g",
		"--mount", "type=volume,source="+id.name+",target=/profile", config.Image)
	if err != nil {
		return nil, fmt.Errorf("启动浏览器容器失败: %w", err)
	}
	if !looksLikeID(instance) {
		return nil, errors.New("浏览器 Docker 容器编号无效")
	}
	c := &Container{ResourceID: id.name, docker: d, identity: id, instance: instance}
	c.Chromium, err = d.connectBrowser(ctx, instance)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return nil, errors.Join(err, c.Close(cleanup))
	}
	return c, nil
}

func (c *Container) Close(ctx context.Context) error {
	if c.Chromium != nil {
		c.Chromium.Close()
	}
	return c.docker.stop(ctx, c.identity, c.instance)
}

var browserSocketPath = regexp.MustCompile(`^/devtools/browser/[a-zA-Z0-9_-]+$`)

func (d docker) browserPath(ctx context.Context, instance string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	poll := time.NewTicker(180 * time.Millisecond)
	defer poll.Stop()
	for {
		raw, err := d.run(ctx, "exec", instance, "wget", "-qO-", "http://127.0.0.1:9222/json/version")
		var meta struct{ WebSocketDebuggerURL string }
		if err == nil && json.Unmarshal([]byte(raw), &meta) == nil {
			addr, err := url.Parse(meta.WebSocketDebuggerURL)
			if err == nil && browserSocketPath.MatchString(addr.Path) {
				return addr.Path, nil
			}
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return "", errors.Join(errors.New("未能打开容器 Chromium 会话"), ctx.Err())
		}
	}
}
