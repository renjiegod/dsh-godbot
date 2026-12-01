package semspec

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var root = filepath.Join("..", "..")

type specCase struct {
	id, area, title, coverage string
}

// readSpec parses the case headings and their coverage lines.
func readSpec(t *testing.T) ([]specCase, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "contracts", "semantics", "test-cases.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	heading := regexp.MustCompile(`(?m)^\*\*(SEM-([A-Z]+)-\d+) (.+?)\*\*$`)
	coverage := regexp.MustCompile(`(?m)^- 覆盖：(覆盖|部分|缺口)`)
	matches := heading.FindAllStringSubmatchIndex(text, -1)
	var cases []specCase
	for i, m := range matches {
		end := len(text)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		c := specCase{id: text[m[2]:m[3]], area: text[m[4]:m[5]], title: text[m[6]:m[7]]}
		if found := coverage.FindStringSubmatch(text[m[1]:end]); found != nil {
			c.coverage = found[1]
		} else {
			t.Errorf("%s has no 覆盖 line", c.id)
		}
		cases = append(cases, c)
	}
	return cases, text
}

func TestRegistryMatchesSpec(t *testing.T) {
	spec, _ := readSpec(t)
	if len(spec) != len(Cases) {
		t.Errorf("test-cases.md has %d cases, the registry %d", len(spec), len(Cases))
	}
	seen := map[string]bool{}
	for i, c := range Cases {
		if seen[c.ID] {
			t.Errorf("%s is registered twice", c.ID)
		}
		seen[c.ID] = true
		if i < len(spec) && (spec[i].id != c.ID || spec[i].title != c.Title) {
			t.Errorf("row %d: registry %s %q, test-cases.md %s %q", i, c.ID, c.Title, spec[i].id, spec[i].title)
		}
		if !slices.Contains(Owners, c.Owner) {
			t.Errorf("%s: unknown owner %q", c.ID, c.Owner)
		}
		if _, ok := Steps[c.Step]; !ok {
			t.Errorf("%s: unknown step %q", c.ID, c.Step)
		}
	}
}

// The statistics table at the end of test-cases.md must count what the file holds.
func TestSpecStatistics(t *testing.T) {
	spec, text := readSpec(t)
	type tally [4]int // cases, covered, partial, gaps
	want := map[string]*tally{}
	var areas []string
	var total tally
	for _, c := range spec {
		key := "SEM-" + c.area
		if want[key] == nil {
			want[key] = &tally{}
			areas = append(areas, key)
		}
		slot := map[string]int{"覆盖": 1, "部分": 2, "缺口": 3}[c.coverage]
		want[key][0]++
		want[key][slot]++
		total[0]++
		total[slot]++
	}
	row := regexp.MustCompile(`(?m)^\| (?:\*\*)?(SEM-[A-Z]+|合计)(?:\*\*)? \| (?:\*\*)?(\d+)(?:\*\*)? \| (?:\*\*)?(\d+)(?:\*\*)? \| (?:\*\*)?(\d+)(?:\*\*)? \| (?:\*\*)?(\d+)(?:\*\*)? \|$`)
	got := map[string]tally{}
	for _, m := range row.FindAllStringSubmatch(text[strings.Index(text, "## 统计"):], -1) {
		var counts tally
		for i := range counts {
			counts[i], _ = strconv.Atoi(m[i+2])
		}
		got[m[1]] = counts
	}
	for _, area := range areas {
		if got[area] != *want[area] {
			t.Errorf("%s: table says %v, the cases count %v", area, got[area], *want[area])
		}
	}
	if got["合计"] != total {
		t.Errorf("合计: table says %v, the cases count %v", got["合计"], total)
	}
	if len(got) != len(areas)+1 {
		t.Errorf("the table has %d rows, the file %d areas plus 合计", len(got), len(areas))
	}
}

// Every owner package that exists must run its cases through Run; cases of packages
// P2 has not created yet are listed here as pending, so `go test -v ./...` shows
// all of them.
func TestOwnersRunTheirCases(t *testing.T) {
	for _, owner := range Owners {
		dir := filepath.Join(root, filepath.FromSlash(owner))
		if _, err := os.Stat(dir); err != nil {
			t.Run(strings.ReplaceAll(owner, "/", "_"), func(t *testing.T) {
				for _, c := range Owned(owner) {
					t.Run(c.ID, func(t *testing.T) {
						reason := owner + " does not exist yet; " + c.Pending()
						if RunPending() {
							t.Fatal(reason)
						}
						t.Skip(reason)
					})
				}
			})
			continue
		}
		if len(Owned(owner)) == 0 {
			continue
		}
		tests, _ := filepath.Glob(filepath.Join(dir, "*_test.go"))
		call := `semspec.Run(t, "` + owner + `"`
		found := false
		for _, file := range tests {
			raw, err := os.ReadFile(file)
			if err == nil && strings.Contains(string(raw), call) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s owns %d cases but no test calls %s, …)", owner, len(Owned(owner)), call)
		}
	}
}
