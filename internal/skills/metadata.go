package skills

import (
	"errors"
	"io"
	"maps"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

var namePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func ValidName(name string) bool { return len(name) <= 64 && namePattern.MatchString(name) }

type Metadata struct {
	Name          string
	Description   string
	License       string
	Compatibility string
	Metadata      map[string]string
}

func (m Metadata) clone() Metadata {
	m.Metadata = maps.Clone(m.Metadata)
	return m
}

func parseMetadata(header, directory string) (Metadata, error) {
	invalid := errors.New("invalid SKILL.md YAML frontmatter")
	var doc yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(header))
	if decoder.Decode(&doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return Metadata{}, invalid
	}
	var extra yaml.Node
	if decoder.Decode(&extra) != io.EOF {
		return Metadata{}, invalid
	}
	var metadata Metadata
	fields := doc.Content[0].Content
	seen := make(map[string]bool)
	for i := 0; i < len(fields); i += 2 {
		key, value := fields[i], fields[i+1]
		if !textNode(key) || seen[key.Value] {
			return Metadata{}, invalid
		}
		seen[key.Value] = true
		if key.Value == "metadata" {
			if value.Kind != yaml.MappingNode {
				return Metadata{}, invalid
			}
			metadata.Metadata = make(map[string]string)
			for i := 0; i < len(value.Content); i += 2 {
				k, v := value.Content[i], value.Content[i+1]
				if !textNode(k) || !textNode(v) {
					return Metadata{}, invalid
				}
				if _, exists := metadata.Metadata[k.Value]; exists {
					return Metadata{}, invalid
				}
				metadata.Metadata[k.Value] = v.Value
			}
			continue
		}
		switch key.Value {
		case "name", "description", "license", "compatibility", "allowed-tools":
			if !textNode(value) {
				return Metadata{}, invalid
			}
		}
		switch key.Value {
		case "name":
			metadata.Name = value.Value
		case "description":
			metadata.Description = strings.TrimSpace(value.Value)
		case "license":
			metadata.License = value.Value
		case "compatibility":
			if strings.TrimSpace(value.Value) == "" || utf8.RuneCountInString(value.Value) > 500 {
				return Metadata{}, errors.New("skill compatibility must be 1–500 characters")
			}
			metadata.Compatibility = value.Value
		}
	}
	if !ValidName(metadata.Name) || metadata.Name != directory {
		return Metadata{}, errors.New("skill name must be valid and match its directory")
	}
	if metadata.Description == "" || utf8.RuneCountInString(metadata.Description) > 1024 {
		return Metadata{}, errors.New("skill description must be 1–1024 characters")
	}
	return metadata, nil
}

func textNode(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.ShortTag() == "!!str" &&
		strings.IndexFunc(node.Value, func(r rune) bool {
			return (unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r') || unicode.Is(unicode.Cf, r)
		}) < 0
}
