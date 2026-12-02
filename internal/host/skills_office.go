package host

import (
	_ "embed"
	"slices"
	"strings"
)

//go:embed bundled-skills/office.md
var officeSkillContent string

//go:embed bundled-skills/office-tools.md
var officeToolsSkillContent string

var bundledOfficeSkills = []object{
	{"name": "office", "description": "Choose tools to read and verify Office files and rendered pages.", "content": strings.TrimSpace(officeSkillContent)},
	{"name": "office-tools", "description": "Inspect DOCX, PPTX and XLSX packages offline with godbot office, and create contact sheets.", "content": strings.TrimSpace(officeToolsSkillContent)},
}

func appendOfficeSkills(attached []object) []object {
	for _, skill := range bundledOfficeSkills {
		if !slices.ContainsFunc(attached, func(candidate object) bool { return str(candidate["name"]) == str(skill["name"]) }) {
			attached = append(attached, skill)
		}
	}
	return attached
}
