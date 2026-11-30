package tools

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	maxSkillEntries          = 256
	maxSkillFrontmatter      = 16 << 10
	maxSkillDescriptionChars = 100
)

type LoadSkillArgs struct {
	Name     string `json:"name"`
	MaxChars *int   `json:"max_chars"`
}

type skillSummary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type skillList struct {
	Skills    []skillSummary `json:"skills"`
	Truncated bool           `json:"truncated,omitempty"`
}

func listSkills(workspace string) (any, error) {
	result := skillList{Skills: []skillSummary{}}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	skills, _, err := openChildDir(root, "skills")
	if errors.Is(err, fs.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	defer skills.Close()
	dir, err := skills.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(maxSkillEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxSkillEntries {
		result.Truncated = true
		entries = entries[:maxSkillEntries]
	}
	for _, entry := range entries {
		if !entry.IsDir() || !validSkillName(entry.Name()) {
			continue
		}
		if summary, ok := summarizeSkill(skills, entry.Name()); ok {
			result.Skills = append(result.Skills, summary)
		}
	}
	sort.Slice(result.Skills, func(i, j int) bool { return result.Skills[i].Name < result.Skills[j].Name })
	return result, nil
}

func loadSkill(workspace string, a LoadSkillArgs) (any, error) {
	if !validSkillName(a.Name) {
		return nil, errors.New("name must be a safe skill directory name")
	}
	limit, err := textLimit(a.MaxChars)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	skills, _, err := openChildDir(root, "skills")
	if err != nil {
		return nil, err
	}
	defer skills.Close()
	skill, _, err := openChildDir(skills, a.Name)
	if err != nil {
		return nil, err
	}
	defer skill.Close()
	data, _, err := readRootedText(skill, "SKILL.md", os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	return excerpt(data, position{}, limit)
}

func validSkillName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i, c := range name {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if i > 0 && (c == '-' || c == '_') {
			continue
		}
		return false
	}
	return true
}

func summarizeSkill(skills *os.Root, name string) (skillSummary, bool) {
	skill, _, err := openChildDir(skills, name)
	if err != nil {
		return skillSummary{}, false
	}
	defer skill.Close()
	f, err := openRootedText(skill, "SKILL.md", os.O_RDONLY)
	if err != nil {
		return skillSummary{}, false
	}
	defer f.Close()
	header, ok := readSkillFrontmatter(f)
	if !ok {
		return skillSummary{}, false
	}
	var doc yaml.Node
	if yaml.Unmarshal([]byte(header), &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return skillSummary{}, false
	}
	var summary skillSummary
	var seenName, seenDescription bool
	fields := doc.Content[0].Content
	for i := 0; i < len(fields); i += 2 {
		key, value := fields[i], fields[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			continue
		}
		switch key.Value {
		case "name":
			if seenName || value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return skillSummary{}, false
			}
			seenName, summary.Name = true, value.Value
		case "description":
			if seenDescription || value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return skillSummary{}, false
			}
			seenDescription, summary.Description = true, value.Value
		}
	}
	if !seenName || summary.Name != name || !seenDescription || strings.TrimSpace(summary.Description) == "" || checkText(summary.Description) != nil {
		return skillSummary{}, false
	}
	count := 0
	for offset := range summary.Description {
		if count == maxSkillDescriptionChars {
			summary.Description = summary.Description[:offset]
			break
		}
		count++
	}
	return summary, true
}

func readSkillFrontmatter(r io.Reader) (string, bool) {
	reader := bufio.NewReader(io.LimitReader(r, maxSkillFrontmatter+1))
	first, err := reader.ReadString('\n')
	if err != nil || !frontmatterFence(strings.TrimPrefix(first, "\ufeff")) {
		return "", false
	}
	var header strings.Builder
	total := len(first)
	for {
		line, err := reader.ReadString('\n')
		total += len(line)
		if total > maxSkillFrontmatter {
			return "", false
		}
		if frontmatterFence(line) {
			return header.String(), checkText(header.String()) == nil
		}
		if err != nil {
			return "", false
		}
		header.WriteString(line)
	}
}

func frontmatterFence(s string) bool { return strings.TrimRight(s, "\r\n \t") == "---" }
