package v4log

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// TestCorpus decodes every session log under GODBOT_V4LOG_CORPUS (a dsh sessions
// root, or a copy of one) and reports aggregates only: no content leaves the test.
func TestCorpus(t *testing.T) {
	root := os.Getenv("GODBOT_V4LOG_CORPUS")
	if root == "" {
		t.Skip("GODBOT_V4LOG_CORPUS not set")
	}
	started := time.Now()
	var logs, events, torn, tails, suppressed int
	var bytesRead int64
	types := map[string]int{}
	var failures []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || (entry.Name() != "session.v4.jsonl.zstd" && entry.Name() != "session.v4.jsonl") {
			return nil
		}
		info, _ := entry.Info()
		bytesRead += info.Size()
		logs++
		log, err := ReadFile(path)
		if err != nil {
			failures = append(failures, filepath.Base(filepath.Dir(path))+": "+err.Error()[len(path)+2:])
			return nil
		}
		events += len(log.Events)
		if log.TornFrame {
			torn++
		}
		if log.TornTail > 0 {
			tails++
		}
		suppressed += log.Suppressed
		for _, event := range log.Events {
			types[event.Type]++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(types))
	for name := range types {
		names = append(names, name)
	}
	sort.Strings(names)
	t.Logf("logs=%d bytes=%d events=%d eventTypes=%d tornFrames=%d tornTails=%d suppressedLines=%d failures=%d elapsed=%s",
		logs, bytesRead, events, len(types), torn, tails, suppressed, len(failures), time.Since(started).Round(time.Millisecond))
	for _, failure := range failures {
		t.Errorf("parse failure: %s", failure)
	}
}
