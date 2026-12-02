package browser

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestContainerBrowserIsolationAndRecovery(t *testing.T) {
	image := os.Getenv("GODBOT_TEST_BROWSER_IMAGE")
	if image == "" {
		t.Skip("set GODBOT_TEST_BROWSER_IMAGE to a local Godbot browser fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	home := t.TempDir()
	for _, id := range []string{"first", "second"} {
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := RemoveContainerVolume(cleanup, home, id); err != nil {
				t.Errorf("remove %s fixture volume: %v", id, err)
			}
		})
	}

	open := func(botID string) *Container {
		t.Helper()
		c, err := LaunchContainer(ctx, ContainerConfig{Image: image}, home, botID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.docker.inspect(ctx, "container", c.instance)
		if err != nil || got.ID != c.instance || c.identity.check(got, "container") != nil {
			t.Fatalf("container identity: %+v, %v", got, err)
		}
		if ports, err := c.docker.run(ctx, "container", "port", c.instance); err != nil || ports != "" {
			t.Fatalf("container exposed DevTools: %q, %v", ports, err)
		}
		const html = `<!doctype html><title>Isolated browser</title>
<input aria-label="Account" style="position:absolute;left:16px;top:16px;width:600px;height:48px">
<output style="position:absolute;left:16px;top:90px"></output>
<script>
const field = document.querySelector('input');
const output = document.querySelector('output');
field.value = localStorage.getItem('user') || '';
const show = () => { output.textContent = 'Signed in as ' + (field.value || 'guest'); };
field.oninput = () => { localStorage.setItem('user', field.value); show(); };
show();
</script>`
		if _, err := c.docker.run(ctx, "exec", "-d", c.instance, "sh", "-c",
			`set -eu; dir=$(mktemp -d); printf %s "$1" > "$dir/index.html"; exec httpd -f -p 127.0.0.1:8090 -h "$dir"`,
			"fixture", html); err != nil {
			t.Fatal(err)
		}
		const address = "http://127.0.0.1:8090/"
		ready, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for {
			if _, err := c.docker.run(ready, "exec", c.instance, "wget", "-qO-", address); err == nil {
				break
			}
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ready.Done():
				t.Fatal("fixture page did not start")
			}
		}
		if err := c.Chromium.Navigate(ctx, address); err != nil {
			t.Fatal(err)
		}
		return c
	}
	assertText := func(c *Container, name string) {
		t.Helper()
		page, err := c.Chromium.Page(ctx, true)
		if err != nil || page.Title != "Isolated browser" || strings.TrimSpace(page.Text) != "Signed in as "+name {
			t.Fatalf("%s page = %+v, %v", name, page, err)
		}
	}
	write := func(c *Container, value string) {
		t.Helper()
		if err := c.Chromium.Click(ctx, .12, .05); err != nil {
			t.Fatal(err)
		}
		if err := c.Chromium.Text(ctx, value); err != nil {
			t.Fatal(err)
		}
	}

	first, second := open("first"), open("second")
	if first.ResourceID == second.ResourceID {
		t.Fatal("Bots shared a browser resource")
	}
	assertText(first, "guest")
	assertText(second, "guest")
	write(first, "account-one")
	assertText(second, "guest")
	write(second, "account-two")
	assertText(first, "account-one")
	assertText(second, "account-two")
	if screenshot, err := first.Chromium.Screenshot(ctx); err != nil || len(screenshot) < 128 {
		t.Fatalf("container Chrome screenshot failed: %v", err)
	}
	const terminalTitle = "Virtual desktop fixture"
	const receipt = "/profile/work/desktop-fixture-receipt"
	if _, err := first.docker.run(ctx, "exec", "-d", first.instance, "xterm", "-title", terminalTitle, "-e", "sh", "-c",
		`printf '%s' 'Enter fixture value: '; IFS= read -r line && printf %s "$line" > "$1"; sleep 20`, "fixture", receipt); err != nil {
		t.Fatal(err)
	}
	var frame DesktopFrame
	ready := time.NewTimer(10 * time.Second)
	defer ready.Stop()
	for frame.Title != terminalTitle {
		frame, _ = first.DesktopFrame(ctx)
		if frame.Title == terminalTitle {
			break
		}
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ready.C:
			t.Fatal("fixture terminal did not gain focus")
		}
	}
	if len(frame.Data) < 128 {
		t.Fatal("fixture desktop frame contains no image")
	}
	if err := first.DesktopInput(ctx, "1", DesktopAction{Kind: "text", Text: "REFUSED"}); err == nil || !strings.Contains(err.Error(), "切换") {
		t.Fatalf("stale window was not refused: %v", err)
	}
	const expectedReceipt = "synthetic desktop receipt"
	if err := first.DesktopInput(ctx, frame.Window, DesktopAction{Kind: "text", Text: expectedReceipt}); err != nil {
		t.Fatal(err)
	}
	if err := first.DesktopInput(ctx, frame.Window, DesktopAction{Kind: "key", Key: "Enter"}); err != nil {
		t.Fatal(err)
	}
	bytes, err := first.docker.run(ctx, "exec", first.instance, "cat", receipt)
	if err != nil || bytes != expectedReceipt {
		t.Fatalf("fixture desktop receipt = %q, %v", bytes, err)
	}
	t.Log("isolated X11 frame, stale window refusal, stdin text and key confirmed by the container receipt")
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	reopened := open("first")
	if reopened.ResourceID != first.ResourceID || reopened.instance == first.instance {
		t.Fatal("reopened browser did not preserve profile ownership")
	}
	assertText(reopened, "account-one")
	t.Log("separate container profiles, real CDP input and frame, account persisted across reopening")

	// Both live Docker containers are still attached. Recovery models a new
	// Host cleaning up only the previous instances in this fixture's profile.
	if err := RecoverContainers(ctx, home); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Container{reopened, second} {
		if got, err := c.docker.inspect(ctx, "container", c.instance); err != nil || got.ID != "" {
			t.Fatalf("fixture browser survived recovery: %+v, %v", got, err)
		}
		if got, err := c.docker.inspect(ctx, "volume", c.ResourceID); err != nil || got.ID == "" {
			t.Fatalf("fixture volume lost during recovery: %+v, %v", got, err)
		}
	}
	t.Log("profile-validated crash recovery released the containers and retained the volumes")
}
