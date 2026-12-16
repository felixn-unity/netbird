package scim

import (
	"encoding/json"
	"strings"
)

// userPatchAttributes turns a user PATCH into the attributes to write. Okta
// sends `replace` on `active`, with or without a path; other attributes are
// handled when sent the same way. Unknown attributes are ignored.
func userPatchAttributes(req *patchRequest) (userAttributes, error) {
	var attrs userAttributes
	for _, op := range req.Operations {
		switch strings.ToLower(op.Op) {
		case "replace", "add":
		case "remove":
			continue
		default:
			return attrs, badRequest("invalidSyntax", "unsupported patch op %q", op.Op)
		}

		if err := applyUserPatchValue(&attrs, strings.TrimSpace(op.Path), op.Value); err != nil {
			return attrs, err
		}
	}
	return attrs, nil
}

func applyUserPatchValue(attrs *userAttributes, path string, value any) error {
	if path == "" {
		var partial userResource
		if err := remarshal(value, &partial); err != nil {
			return badRequest("invalidValue", "patch value is not a user object")
		}
		mergeUserAttributes(attrs, partial.attributes())
		return nil
	}

	switch strings.ToLower(path) {
	case "active":
		active, err := patchBool(value)
		if err != nil {
			return err
		}
		attrs.Active = &active
	case "username":
		if s, ok := value.(string); ok && strings.Contains(s, "@") {
			attrs.Email = strings.TrimSpace(s)
		}
	case "displayname", "name.formatted":
		if s, ok := value.(string); ok {
			attrs.Name = strings.TrimSpace(s)
		}
	}
	return nil
}

func mergeUserAttributes(dst *userAttributes, src userAttributes) {
	if src.Email != "" {
		dst.Email = src.Email
	}
	if src.Name != "" {
		dst.Name = src.Name
	}
	if src.Active != nil {
		dst.Active = src.Active
	}
}

// patchBool accepts a JSON boolean or the strings "true"/"false", which some
// clients send.
func patchBool(value any) (bool, error) {
	switch v := value.(type) {
	case bool:
		return v, nil
	case string:
		switch strings.ToLower(v) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	}
	return false, badRequest("invalidValue", "active must be a boolean")
}

// groupPatchChange turns a group PATCH into a rename and a new member set,
// starting from the current members.
func groupPatchChange(req *patchRequest, current []reference) (groupChange, error) {
	members := referenceValues(current)
	var change groupChange

	for _, op := range req.Operations {
		var err error
		switch strings.ToLower(op.Op) {
		case "add":
			members, err = addMembers(members, op)
		case "remove":
			members, err = removeMembers(members, op)
		case "replace":
			members, err = replaceGroupValue(&change, members, op)
		default:
			err = badRequest("invalidSyntax", "unsupported patch op %q", op.Op)
		}
		if err != nil {
			return change, err
		}
	}

	change.members = members
	change.setAll = true
	return change, nil
}

func addMembers(members []string, op patchOperation) ([]string, error) {
	if !strings.EqualFold(strings.TrimSpace(op.Path), "members") {
		return nil, badRequest("invalidPath", "unsupported add path %q", op.Path)
	}
	refs, err := decodeReferences(op.Value)
	if err != nil {
		return nil, err
	}
	return append(members, referenceValues(refs)...), nil
}

func removeMembers(members []string, op patchOperation) ([]string, error) {
	path := strings.TrimSpace(op.Path)
	if id, ok := memberFromPath(path); ok {
		return without(members, map[string]bool{id: true}), nil
	}
	if !strings.EqualFold(path, "members") {
		return nil, badRequest("invalidPath", "unsupported remove path %q", op.Path)
	}
	if op.Value == nil {
		return []string{}, nil
	}
	refs, err := decodeReferences(op.Value)
	if err != nil {
		return nil, err
	}
	drop := make(map[string]bool, len(refs))
	for _, r := range refs {
		drop[r.Value] = true
	}
	return without(members, drop), nil
}

func replaceGroupValue(change *groupChange, members []string, op patchOperation) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(op.Path)) {
	case "":
		var partial struct {
			DisplayName string       `json:"displayName"`
			Members     *[]reference `json:"members"`
		}
		if err := remarshal(op.Value, &partial); err != nil {
			return nil, badRequest("invalidValue", "patch value is not a group object")
		}
		if name := strings.TrimSpace(partial.DisplayName); name != "" {
			change.name = name
		}
		if partial.Members != nil {
			return referenceValues(*partial.Members), nil
		}
		return members, nil
	case "displayname":
		name, ok := op.Value.(string)
		if !ok {
			return nil, badRequest("invalidValue", "displayName must be a string")
		}
		change.name = strings.TrimSpace(name)
		return members, nil
	case "members":
		refs, err := decodeReferences(op.Value)
		if err != nil {
			return nil, err
		}
		return referenceValues(refs), nil
	default:
		return nil, badRequest("invalidPath", "unsupported replace path %q", op.Path)
	}
}

func decodeReferences(value any) ([]reference, error) {
	var refs []reference
	if err := remarshal(value, &refs); err != nil {
		var single reference
		if err := remarshal(value, &single); err != nil || single.Value == "" {
			return nil, badRequest("invalidValue", "members must be a list of {\"value\": id}")
		}
		refs = []reference{single}
	}
	return refs, nil
}

func referenceValues(refs []reference) []string {
	values := make([]string, 0, len(refs))
	for _, r := range refs {
		if v := strings.TrimSpace(r.Value); v != "" {
			values = append(values, v)
		}
	}
	return values
}

func without(values []string, drop map[string]bool) []string {
	result := make([]string, 0, len(values))
	for _, v := range values {
		if !drop[v] {
			result = append(result, v)
		}
	}
	return result
}

func remarshal(src, dst any) error {
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
