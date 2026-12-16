package scim

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/rs/xid"
	log "github.com/sirupsen/logrus"

	"github.com/netbirdio/netbird/idp/dex"
	"github.com/netbirdio/netbird/management/server"
	"github.com/netbirdio/netbird/management/server/account"
	"github.com/netbirdio/netbird/management/server/activity"
	"github.com/netbirdio/netbird/management/server/store"
	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/shared/management/integration_reference"
)

const (
	integrationType = "okta-scim"
	serviceUserName = "Okta SCIM"
)

var (
	integrationRef = integration_reference.IntegrationReference{ID: 1, IntegrationType: integrationType}
	// Okta user IDs and xid group IDs are both plain alphanumerics.
	resourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	// oktaUserIDPattern guards user creation: a value that is not an Okta user ID
	// would give the user an ID their Okta login never produces, so the first
	// login would create a duplicate.
	oktaUserIDPattern = regexp.MustCompile(`^00u[A-Za-z0-9]{1,61}$`)
)

// scope is what every SCIM request acts within, resolved once on first use.
type scope struct {
	accountID   string
	connectorID string
	initiatorID string
}

type connectorLister func(ctx context.Context, accountID string) ([]*types.IdentityProvider, error)

// Service maps SCIM users and groups onto NetBird users and groups through the
// account manager, so writes behave exactly like dashboard edits.
type Service struct {
	am             account.Manager
	cfg            Config
	listConnectors connectorLister

	// writeMu serializes SCIM writes: group membership is a read-modify-write
	// over many users' auto groups.
	writeMu sync.Mutex

	scopeMu sync.Mutex
	scope   *scope
}

// NewService creates a SCIM service over the given account manager.
func NewService(am account.Manager, cfg Config) *Service {
	return &Service{
		am:  am,
		cfg: cfg,
		listConnectors: func(ctx context.Context, accountID string) ([]*types.IdentityProvider, error) {
			return am.GetIdentityProviders(ctx, accountID, activity.SystemInitiator)
		},
	}
}

func (s *Service) store() store.Store {
	return s.am.GetStore()
}

func (s *Service) resolveScope(ctx context.Context) (scope, error) {
	s.scopeMu.Lock()
	defer s.scopeMu.Unlock()

	if s.scope != nil {
		return *s.scope, nil
	}

	accountID, err := s.resolveAccount(ctx)
	if err != nil {
		return scope{}, err
	}
	connectorID, err := s.resolveConnector(ctx, accountID)
	if err != nil {
		return scope{}, err
	}
	initiatorID, err := s.ensureServiceUser(ctx, accountID)
	if err != nil {
		return scope{}, err
	}
	s.warnIfPropagationDisabled(ctx, accountID)

	s.scope = &scope{accountID: accountID, connectorID: connectorID, initiatorID: initiatorID}
	log.WithContext(ctx).Infof("SCIM provisioning into account %s for connector %s", accountID, connectorID)
	return *s.scope, nil
}

func (s *Service) resolveAccount(ctx context.Context) (string, error) {
	if s.cfg.AccountID != "" {
		if _, err := s.store().GetAccountSettings(ctx, store.LockingStrengthNone, s.cfg.AccountID); err != nil {
			return "", unavailable("account %s from %s not found", s.cfg.AccountID, EnvAccountID)
		}
		return s.cfg.AccountID, nil
	}

	count, err := s.store().GetAccountsCounter(ctx)
	if err != nil {
		return "", fmt.Errorf("count accounts: %w", err)
	}
	if count != 1 {
		return "", unavailable("found %d accounts; set %s", count, EnvAccountID)
	}
	return s.store().GetAnyAccountID(ctx)
}

func (s *Service) resolveConnector(ctx context.Context, accountID string) (string, error) {
	providers, err := s.listConnectors(ctx, accountID)
	if err != nil {
		return "", fmt.Errorf("list identity providers: %w", err)
	}

	var okta []string
	for _, p := range providers {
		if p.Type == types.IdentityProviderTypeOkta {
			okta = append(okta, p.ID)
		}
	}

	if s.cfg.ConnectorID != "" {
		if !slices.Contains(okta, s.cfg.ConnectorID) {
			return "", unavailable("Okta identity provider %s from %s not found", s.cfg.ConnectorID, EnvConnectorID)
		}
		return s.cfg.ConnectorID, nil
	}
	if len(okta) != 1 {
		return "", unavailable("found %d Okta identity providers; add one or set %s", len(okta), EnvConnectorID)
	}
	return okta[0], nil
}

// ensureServiceUser returns the admin service user SCIM acts as, creating it on
// first use. Only an admin service user may delete integration groups.
func (s *Service) ensureServiceUser(ctx context.Context, accountID string) (string, error) {
	users, err := s.store().GetAccountUsers(ctx, store.LockingStrengthNone, accountID)
	if err != nil {
		return "", fmt.Errorf("get account users: %w", err)
	}
	for _, u := range users {
		if u.IsServiceUser && u.ServiceUserName == serviceUserName && u.Role == types.UserRoleAdmin {
			return u.Id, nil
		}
	}

	created, err := s.am.CreateUser(ctx, accountID, activity.SystemInitiator, &types.UserInfo{
		Name:          serviceUserName,
		Role:          string(types.UserRoleAdmin),
		IsServiceUser: true,
		NonDeletable:  true,
		AutoGroups:    []string{},
	})
	if err != nil {
		return "", fmt.Errorf("create SCIM service user: %w", err)
	}
	return created.ID, nil
}

func (s *Service) warnIfPropagationDisabled(ctx context.Context, accountID string) {
	settings, err := s.store().GetAccountSettings(ctx, store.LockingStrengthNone, accountID)
	if err != nil {
		log.WithContext(ctx).Debugf("failed to read account settings: %v", err)
		return
	}
	if !settings.GroupsPropagationEnabled {
		log.WithContext(ctx).Warnf("SCIM: user group propagation is disabled in account %s, so group membership does not move peers", accountID)
	}
}

// scimUserID returns the SCIM ID (the Okta user ID) of a NetBird user of the
// SCIM connector.
func scimUserID(sc scope, u *types.User) (string, bool) {
	if u.IsServiceUser {
		return "", false
	}
	upstream, connector, err := dex.DecodeDexUserID(u.Id)
	if err != nil || connector != sc.connectorID || upstream == "" {
		return "", false
	}
	return upstream, true
}

func isSCIMGroup(g *types.Group) bool {
	return g.Issued == types.GroupIssuedIntegration && g.IntegrationReference.IntegrationType == integrationType
}

func validResourceID(id string) bool {
	return resourceIDPattern.MatchString(id)
}

// accountState is a snapshot of the account's users and SCIM groups.
type accountState struct {
	users      []*types.User
	byScimID   map[string]*types.User
	scimGroups map[string]*types.Group
	allGroups  []*types.Group
}

func (s *Service) loadState(ctx context.Context, sc scope) (*accountState, error) {
	users, err := s.store().GetAccountUsers(ctx, store.LockingStrengthNone, sc.accountID)
	if err != nil {
		return nil, fmt.Errorf("get account users: %w", err)
	}
	groups, err := s.store().GetAccountGroups(ctx, store.LockingStrengthNone, sc.accountID)
	if err != nil {
		return nil, fmt.Errorf("get account groups: %w", err)
	}

	st := &accountState{
		users:      users,
		byScimID:   make(map[string]*types.User),
		scimGroups: make(map[string]*types.Group),
		allGroups:  groups,
	}
	for _, u := range users {
		if id, ok := scimUserID(sc, u); ok {
			st.byScimID[id] = u
		}
	}
	for _, g := range groups {
		if isSCIMGroup(g) {
			st.scimGroups[g.ID] = g
		}
	}
	return st, nil
}

// members returns the SCIM users holding the group in their auto groups.
func (st *accountState) members(groupID string) []reference {
	refs := make([]reference, 0)
	for id, u := range st.byScimID {
		if slices.Contains(u.AutoGroups, groupID) {
			refs = append(refs, reference{Value: id, Display: u.Email})
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Value < refs[j].Value })
	return refs
}

func (st *accountState) userResource(id string, u *types.User) *userResource {
	active := !u.Blocked && !u.PendingApproval
	res := &userResource{
		Schemas:     []string{schemaUser},
		ID:          id,
		ExternalID:  id,
		UserName:    u.Email,
		DisplayName: u.Name,
		Active:      &active,
		Groups:      make([]reference, 0),
		Meta:        &meta{ResourceType: "User"},
	}
	if u.Name != "" {
		res.Name = &personName{Formatted: u.Name}
	}
	if u.Email != "" {
		res.Emails = []email{{Value: u.Email, Type: "work", Primary: true}}
	}
	for _, gid := range u.AutoGroups {
		if g, ok := st.scimGroups[gid]; ok {
			res.Groups = append(res.Groups, reference{Value: g.ID, Display: g.Name})
		}
	}
	return res
}

func (st *accountState) groupResource(g *types.Group) *groupResource {
	return &groupResource{
		Schemas:     []string{schemaGroup},
		ID:          g.ID,
		DisplayName: g.Name,
		Members:     st.members(g.ID),
		Meta:        &meta{ResourceType: "Group"},
	}
}

// ListUsers returns the SCIM users matching the optional filter, ordered by ID.
func (s *Service) ListUsers(ctx context.Context, filter *eqFilter) ([]*userResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}

	match, err := userMatcher(filter)
	if err != nil {
		return nil, err
	}

	result := make([]*userResource, 0, len(st.byScimID))
	for id, u := range st.byScimID {
		if match(id, u) {
			result = append(result, st.userResource(id, u))
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

func userMatcher(filter *eqFilter) (func(id string, u *types.User) bool, error) {
	if filter == nil {
		return func(string, *types.User) bool { return true }, nil
	}
	switch strings.ToLower(filter.Attribute) {
	case "username", "emails.value":
		return func(_ string, u *types.User) bool { return strings.EqualFold(u.Email, filter.Value) }, nil
	case "id", "externalid":
		return func(id string, _ *types.User) bool { return id == filter.Value }, nil
	default:
		return nil, badRequest("invalidFilter", "filtering users on %q is not supported", filter.Attribute)
	}
}

// GetUser returns one SCIM user.
func (s *Service) GetUser(ctx context.Context, id string) (*userResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}
	u, ok := st.byScimID[id]
	if !ok {
		return nil, notFound("user %s not found", id)
	}
	return st.userResource(id, u), nil
}

// CreateUser provisions a user. Its NetBird ID is derived from externalId, the
// Okta user ID, so the user's first login through Okta finds this record.
func (s *Service) CreateUser(ctx context.Context, res *userResource) (*userResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}

	externalID := strings.TrimSpace(res.ExternalID)
	if !oktaUserIDPattern.MatchString(externalID) {
		return nil, badRequest("invalidValue", "externalId must be the Okta user ID")
	}
	attrs := res.attributes()
	if attrs.Email == "" {
		return nil, badRequest("invalidValue", "userName or emails must hold the user's email")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	nbID := dex.EncodeDexUserID(externalID, sc.connectorID)
	if _, err := s.store().GetUserByUserID(ctx, store.LockingStrengthNone, nbID); err == nil {
		return nil, conflict("user with externalId %s already exists", externalID)
	}

	user := types.NewUser(nbID, types.UserRoleUser, false, false, "", []string{}, types.UserIssuedIntegration, attrs.Email, attrs.Name)
	user.IntegrationReference = integrationRef
	user.Blocked = attrs.Active != nil && !*attrs.Active

	if _, err := s.am.SaveOrAddUsers(ctx, sc.accountID, sc.initiatorID, []*types.User{user}, true); err != nil {
		return nil, err
	}
	return s.getUserLocked(ctx, sc, externalID)
}

func (s *Service) getUserLocked(ctx context.Context, sc scope, id string) (*userResource, error) {
	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}
	u, ok := st.byScimID[id]
	if !ok {
		return nil, notFound("user %s not found", id)
	}
	return st.userResource(id, u), nil
}

// ReplaceUser applies a full user update (PUT).
func (s *Service) ReplaceUser(ctx context.Context, id string, res *userResource) (*userResource, error) {
	return s.updateUser(ctx, id, func(*types.User) (userAttributes, error) {
		return res.attributes(), nil
	})
}

// PatchUser applies a PATCH request to a user.
func (s *Service) PatchUser(ctx context.Context, id string, req *patchRequest) (*userResource, error) {
	return s.updateUser(ctx, id, func(*types.User) (userAttributes, error) {
		return userPatchAttributes(req)
	})
}

// DeactivateUser blocks a user. Users are never deleted through SCIM: deleting
// removes their peers and could reach back into the IdP.
func (s *Service) DeactivateUser(ctx context.Context, id string) error {
	inactive := false
	_, err := s.updateUser(ctx, id, func(*types.User) (userAttributes, error) {
		return userAttributes{Active: &inactive}, nil
	})
	return err
}

func (s *Service) updateUser(ctx context.Context, id string, attrsFor func(*types.User) (userAttributes, error)) (*userResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}
	current, ok := st.byScimID[id]
	if !ok {
		return nil, notFound("user %s not found", id)
	}
	attrs, err := attrsFor(current)
	if err != nil {
		return nil, err
	}
	if err := s.applyUserAttributes(ctx, sc, current, attrs); err != nil {
		return nil, err
	}
	return s.getUserLocked(ctx, sc, id)
}

func (s *Service) applyUserAttributes(ctx context.Context, sc scope, current *types.User, attrs userAttributes) error {
	activate := attrs.Active != nil && *attrs.Active
	if activate && current.PendingApproval {
		if _, err := s.am.ApproveUser(ctx, sc.accountID, sc.initiatorID, current.Id); err != nil {
			return err
		}
		reloaded, err := s.store().GetUserByUserID(ctx, store.LockingStrengthNone, current.Id)
		if err != nil {
			return err
		}
		current = reloaded
	}

	update := current.Copy()
	if attrs.Email != "" {
		update.Email = attrs.Email
	}
	if attrs.Name != "" {
		update.Name = attrs.Name
	}
	if attrs.Active != nil {
		update.Blocked = !*attrs.Active
	}
	update.Issued = types.UserIssuedIntegration
	update.IntegrationReference = integrationRef

	if userUnchanged(current, update) {
		return nil
	}
	_, err := s.am.SaveOrAddUsers(ctx, sc.accountID, sc.initiatorID, []*types.User{update}, false)
	return err
}

func userUnchanged(a, b *types.User) bool {
	return a.Email == b.Email && a.Name == b.Name && a.Blocked == b.Blocked &&
		a.Issued == b.Issued && a.IntegrationReference == b.IntegrationReference
}

// ListGroups returns the SCIM groups matching the optional filter, ordered by ID.
func (s *Service) ListGroups(ctx context.Context, filter *eqFilter) ([]*groupResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}

	match, err := groupMatcher(filter)
	if err != nil {
		return nil, err
	}

	result := make([]*groupResource, 0, len(st.scimGroups))
	for _, g := range st.scimGroups {
		if match(g) {
			result = append(result, st.groupResource(g))
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

func groupMatcher(filter *eqFilter) (func(g *types.Group) bool, error) {
	if filter == nil {
		return func(*types.Group) bool { return true }, nil
	}
	switch strings.ToLower(filter.Attribute) {
	case "displayname":
		return func(g *types.Group) bool { return strings.EqualFold(g.Name, filter.Value) }, nil
	case "id", "externalid":
		return func(g *types.Group) bool { return g.ID == filter.Value }, nil
	default:
		return nil, badRequest("invalidFilter", "filtering groups on %q is not supported", filter.Attribute)
	}
}

// GetGroup returns one SCIM group.
func (s *Service) GetGroup(ctx context.Context, id string) (*groupResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}
	g, ok := st.scimGroups[id]
	if !ok {
		return nil, notFound("group %s not found", id)
	}
	return st.groupResource(g), nil
}

// CreateGroup creates a SCIM group and sets its members.
func (s *Service) CreateGroup(ctx context.Context, res *groupResource) (*groupResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(res.DisplayName)
	if name == "" {
		return nil, badRequest("invalidValue", "displayName is required")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}
	if err := st.checkNameFree(name, ""); err != nil {
		return nil, err
	}
	memberIDs, err := st.resolveMembers(referenceValues(res.Members))
	if err != nil {
		return nil, err
	}

	group := &types.Group{
		ID:                   xid.New().String(),
		AccountID:            sc.accountID,
		Name:                 name,
		Issued:               types.GroupIssuedIntegration,
		IntegrationReference: integrationRef,
		Peers:                []string{},
	}
	if err := s.am.CreateGroups(ctx, sc.accountID, sc.initiatorID, []*types.Group{group}); err != nil {
		return nil, err
	}
	if err := s.setMembers(ctx, sc, st, group.ID, memberIDs); err != nil {
		return nil, err
	}
	return s.getGroupLocked(ctx, sc, group.ID)
}

func (s *Service) getGroupLocked(ctx context.Context, sc scope, id string) (*groupResource, error) {
	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}
	g, ok := st.scimGroups[id]
	if !ok {
		return nil, notFound("group %s not found", id)
	}
	return st.groupResource(g), nil
}

// groupChange is the outcome of a PUT or PATCH: an optional rename and an
// optional new member set.
type groupChange struct {
	name    string
	members []string
	setAll  bool
}

// ReplaceGroup applies a full group update (PUT): rename and full member list.
func (s *Service) ReplaceGroup(ctx context.Context, id string, res *groupResource) (*groupResource, error) {
	return s.updateGroup(ctx, id, func(*accountState) (groupChange, error) {
		return groupChange{name: strings.TrimSpace(res.DisplayName), members: referenceValues(res.Members), setAll: true}, nil
	})
}

// PatchGroup applies a PATCH request to a group.
func (s *Service) PatchGroup(ctx context.Context, id string, req *patchRequest) (*groupResource, error) {
	return s.updateGroup(ctx, id, func(st *accountState) (groupChange, error) {
		return groupPatchChange(req, st.members(id))
	})
}

func (s *Service) updateGroup(ctx context.Context, id string, changeFor func(*accountState) (groupChange, error)) (*groupResource, error) {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return nil, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	st, err := s.loadState(ctx, sc)
	if err != nil {
		return nil, err
	}
	if _, ok := st.scimGroups[id]; !ok {
		return nil, notFound("group %s not found", id)
	}
	change, err := changeFor(st)
	if err != nil {
		return nil, err
	}

	var memberIDs []string
	if change.setAll {
		if memberIDs, err = st.resolveMembers(change.members); err != nil {
			return nil, err
		}
	}
	if err := s.renameGroup(ctx, sc, st, id, change.name); err != nil {
		return nil, err
	}
	if change.setAll {
		if err := s.setMembers(ctx, sc, st, id, memberIDs); err != nil {
			return nil, err
		}
	}
	return s.getGroupLocked(ctx, sc, id)
}

func (s *Service) renameGroup(ctx context.Context, sc scope, st *accountState, id, name string) error {
	if name == "" || name == st.scimGroups[id].Name {
		return nil
	}
	if err := st.checkNameFree(name, id); err != nil {
		return err
	}
	// Load the stored group with its peers: UpdateGroups replaces peer membership
	// with whatever the passed group holds.
	group, err := s.store().GetGroupByID(ctx, store.LockingStrengthNone, sc.accountID, id)
	if err != nil {
		return err
	}
	group.Name = name
	return s.am.UpdateGroups(ctx, sc.accountID, sc.initiatorID, []*types.Group{group})
}

// checkNameFree refuses a name already used by any other group in the account, so
// a pushed Okta group never silently merges with a dashboard group.
func (st *accountState) checkNameFree(name, exceptID string) error {
	for _, g := range st.allGroups {
		if g.ID != exceptID && strings.EqualFold(g.Name, name) {
			return conflict("a group named %q already exists", name)
		}
	}
	return nil
}

// resolveMembers checks that every member is a SCIM user and returns the IDs
// without duplicates.
func (st *accountState) resolveMembers(ids []string) ([]string, error) {
	var missing []string
	seen := make(map[string]struct{}, len(ids))
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if _, ok := st.byScimID[id]; !ok {
			missing = append(missing, id)
			continue
		}
		result = append(result, id)
	}
	if len(missing) > 0 {
		return nil, badRequest("invalidValue", "unknown members: %s", strings.Join(missing, ", "))
	}
	return result, nil
}

// setMembers makes exactly the given SCIM users hold the group in their auto
// groups.
func (s *Service) setMembers(ctx context.Context, sc scope, st *accountState, groupID string, memberIDs []string) error {
	want := make(map[string]bool, len(memberIDs))
	for _, id := range memberIDs {
		want[id] = true
	}

	var updates []*types.User
	for id, u := range st.byScimID {
		if slices.Contains(u.AutoGroups, groupID) == want[id] {
			continue
		}
		updates = append(updates, withGroup(u, groupID, want[id]))
	}
	return s.saveUsers(ctx, sc, updates)
}

func withGroup(u *types.User, groupID string, member bool) *types.User {
	update := u.Copy()
	update.AutoGroups = slices.DeleteFunc(slices.Clone(u.AutoGroups), func(g string) bool { return g == groupID })
	if member {
		update.AutoGroups = append(update.AutoGroups, groupID)
	}
	return update
}

func (s *Service) saveUsers(ctx context.Context, sc scope, updates []*types.User) error {
	if len(updates) == 0 {
		return nil
	}
	_, err := s.am.SaveOrAddUsers(ctx, sc.accountID, sc.initiatorID, updates, false)
	return err
}

// DeleteGroup deletes a SCIM group. Membership is only stripped when it is the
// last thing holding the group; any other reference, such as a policy, refuses
// the delete with no change.
func (s *Service) DeleteGroup(ctx context.Context, id string) error {
	sc, err := s.resolveScope(ctx)
	if err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	st, err := s.loadState(ctx, sc)
	if err != nil {
		return err
	}
	if _, ok := st.scimGroups[id]; !ok {
		return notFound("group %s not found", id)
	}

	err = s.am.DeleteGroup(ctx, sc.accountID, sc.initiatorID, id)
	if err == nil || !isLinkedTo(err, "user") {
		return groupDeleteError(err)
	}

	holders := usersHoldingGroup(st.users, id)
	stripped := make([]*types.User, 0, len(holders))
	for _, u := range holders {
		stripped = append(stripped, withGroup(u, id, false))
	}
	if err := s.saveUsers(ctx, sc, stripped); err != nil {
		return err
	}

	err = s.am.DeleteGroup(ctx, sc.accountID, sc.initiatorID, id)
	if err == nil {
		return nil
	}
	if restoreErr := s.saveUsers(ctx, sc, holders); restoreErr != nil {
		log.WithContext(ctx).Errorf("SCIM: failed to restore members of group %s after a refused delete: %v", id, restoreErr)
	}
	return groupDeleteError(err)
}

func usersHoldingGroup(users []*types.User, groupID string) []*types.User {
	var holders []*types.User
	for _, u := range users {
		if slices.Contains(u.AutoGroups, groupID) {
			holders = append(holders, u)
		}
	}
	return holders
}

func isLinkedTo(err error, resource string) bool {
	var linkErr *server.GroupLinkError
	return errors.As(err, &linkErr) && linkErr.Resource == resource
}

func groupDeleteError(err error) error {
	var linkErr *server.GroupLinkError
	if errors.As(err, &linkErr) {
		return conflict("group is still used by %s %s", linkErr.Resource, linkErr.Name)
	}
	return err
}

// scimError is an error with its SCIM HTTP status and scimType.
type scimError struct {
	status   int
	scimType string
	detail   string
}

func (e *scimError) Error() string {
	return e.detail
}

func badRequest(scimType, format string, args ...any) error {
	return &scimError{status: http.StatusBadRequest, scimType: scimType, detail: fmt.Sprintf(format, args...)}
}

func notFound(format string, args ...any) error {
	return &scimError{status: http.StatusNotFound, detail: fmt.Sprintf(format, args...)}
}

func conflict(format string, args ...any) error {
	return &scimError{status: http.StatusConflict, scimType: "uniqueness", detail: fmt.Sprintf(format, args...)}
}

func unavailable(format string, args ...any) error {
	return &scimError{status: http.StatusServiceUnavailable, detail: "SCIM is not ready: " + fmt.Sprintf(format, args...)}
}
