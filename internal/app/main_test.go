package app

import (
	"os"
	"testing"
)

// helperEnv makes the test binary run a writable host instead of the tests, so a
// G2 test can kill a real host process with SIGKILL.
const helperEnv = "GODBOT_APP_TEST_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "serve" {
		os.Exit(Run([]string{"serve", "--writable", "--no-open", "--listen", "127.0.0.1:0"}, "g2-child", os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}
