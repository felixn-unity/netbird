package scim

import (
	"fmt"
	"regexp"
	"strings"
)

// eqFilter is the only filter form Okta sends: `attribute eq "value"`.
type eqFilter struct {
	Attribute string
	Value     string
}

var eqFilterPattern = regexp.MustCompile(`^\s*([A-Za-z][A-Za-z0-9._]*)\s+(?i:eq)\s+"((?:[^"\\]|\\.)*)"\s*$`)

func parseFilter(raw string) (*eqFilter, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil //nolint:nilnil
	}
	m := eqFilterPattern.FindStringSubmatch(raw)
	if m == nil {
		return nil, fmt.Errorf("unsupported filter %q: only `attribute eq \"value\"` is supported", raw)
	}
	value := strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(m[2])
	return &eqFilter{Attribute: m[1], Value: value}, nil
}

// memberValuePattern matches a PATCH path such as `members[value eq "id"]`.
var memberValuePattern = regexp.MustCompile(`^members\[\s*value\s+(?i:eq)\s+"([^"]*)"\s*\]$`)

func memberFromPath(path string) (string, bool) {
	m := memberValuePattern.FindStringSubmatch(strings.TrimSpace(path))
	if m == nil {
		return "", false
	}
	return m[1], true
}
