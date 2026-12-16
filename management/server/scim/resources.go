package scim

import (
	"strings"
)

const (
	schemaUser         = "urn:ietf:params:scim:schemas:core:2.0:User"
	schemaGroup        = "urn:ietf:params:scim:schemas:core:2.0:Group"
	schemaListResponse = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	schemaError        = "urn:ietf:params:scim:api:messages:2.0:Error"
)

type userResource struct {
	Schemas     []string    `json:"schemas"`
	ID          string      `json:"id,omitempty"`
	ExternalID  string      `json:"externalId,omitempty"`
	UserName    string      `json:"userName"`
	Name        *personName `json:"name,omitempty"`
	DisplayName string      `json:"displayName,omitempty"`
	Emails      []email     `json:"emails,omitempty"`
	Active      *bool       `json:"active,omitempty"`
	Groups      []reference `json:"groups,omitempty"`
	Meta        *meta       `json:"meta,omitempty"`
}

type personName struct {
	Formatted  string `json:"formatted,omitempty"`
	GivenName  string `json:"givenName,omitempty"`
	FamilyName string `json:"familyName,omitempty"`
}

type email struct {
	Value   string `json:"value"`
	Type    string `json:"type,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

type reference struct {
	Value   string `json:"value"`
	Display string `json:"display,omitempty"`
}

type groupResource struct {
	Schemas     []string    `json:"schemas"`
	ID          string      `json:"id,omitempty"`
	DisplayName string      `json:"displayName"`
	Members     []reference `json:"members"`
	Meta        *meta       `json:"meta,omitempty"`
}

type meta struct {
	ResourceType string `json:"resourceType"`
}

type listResponse struct {
	Schemas      []string `json:"schemas"`
	TotalResults int      `json:"totalResults"`
	StartIndex   int      `json:"startIndex"`
	ItemsPerPage int      `json:"itemsPerPage"`
	Resources    []any    `json:"Resources"`
}

type patchRequest struct {
	Schemas    []string         `json:"schemas"`
	Operations []patchOperation `json:"Operations"`
}

type patchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path,omitempty"`
	Value any    `json:"value,omitempty"`
}

type errorResponse struct {
	Schemas  []string `json:"schemas"`
	Status   string   `json:"status"`
	ScimType string   `json:"scimType,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

// userAttributes are the user fields SCIM writes to NetBird.
type userAttributes struct {
	Email  string
	Name   string
	Active *bool
}

func (r *userResource) attributes() userAttributes {
	return userAttributes{
		Email:  r.primaryEmail(),
		Name:   r.displayName(),
		Active: r.Active,
	}
}

// primaryEmail prefers userName, which Okta sends as the email when the app's
// username format is Email.
func (r *userResource) primaryEmail() string {
	if strings.Contains(r.UserName, "@") {
		return strings.TrimSpace(r.UserName)
	}
	for _, e := range r.Emails {
		if e.Primary {
			return strings.TrimSpace(e.Value)
		}
	}
	if len(r.Emails) > 0 {
		return strings.TrimSpace(r.Emails[0].Value)
	}
	return ""
}

func (r *userResource) displayName() string {
	if name := strings.TrimSpace(r.DisplayName); name != "" {
		return name
	}
	if r.Name == nil {
		return ""
	}
	if name := strings.TrimSpace(r.Name.Formatted); name != "" {
		return name
	}
	return strings.TrimSpace(strings.Join([]string{r.Name.GivenName, r.Name.FamilyName}, " "))
}
