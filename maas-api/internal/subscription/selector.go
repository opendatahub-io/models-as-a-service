package subscription

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/models"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
)

// Phase constants for MaaSSubscription status.
// These must match the Phase values defined in maas-controller/api/maas/v1alpha1/common_types.go.
const (
	PhasePending  = "Pending"
	PhaseActive   = "Active"
	PhaseDegraded = "Degraded"
	PhaseFailed   = "Failed"
	PhaseInvalid  = "Invalid"
)

// MaaSModelRef spec.modelRef.kind values.
// modelRefLLMISvcLegacy is the pre-rename spelling; objects created before the
// rename keep it, and the controller still registers a handler for it.
const (
	modelRefLLMISvc       = "LLMInferenceService"
	modelRefLLMISvcLegacy = "llmisvc"
	modelRefExternalModel = "ExternalModel"
)

// phaseFromReady preserves the phase used by the gateway and error responses.
// Only Ready=False distinguishes failures by reason. Missing status means
// unreconciled, while Unknown and unfamiliar reasons map to Pending.
func phaseFromReady(status metav1.ConditionStatus, reason string) string {
	switch status {
	case "":
		return ""
	case metav1.ConditionTrue:
		return PhaseActive
	case metav1.ConditionUnknown:
		return PhasePending
	case metav1.ConditionFalse:
		switch reason {
		case "PartialFailure":
			return PhaseDegraded
		case "ReconcileFailed":
			return PhaseFailed
		case "InvalidSpec":
			return PhaseInvalid
		}
	}
	return PhasePending
}

// Lister provides access to MaaSSubscription resources from an informer cache.
type Lister interface {
	List() ([]*unstructured.Unstructured, error)
}

// ModelAccessChecker determines whether a user has access to a specific model.
type ModelAccessChecker interface {
	AuthorizedModels(groups []string, username string) (map[authpolicy.ModelKey]bool, error)
}

// Selector handles subscription selection logic.
type Selector struct {
	lister                Lister
	modelLister           models.MaaSModelRefLister
	accessChecker         ModelAccessChecker
	subjectInventory      authpolicy.SubjectInventoryProvider
	guardrailResolver     GuardrailPlanResolver
	logger                *logger.Logger
	tenantName            string
	subscriptionNamespace string
}

// SelectorOption configures a Selector.
type SelectorOption func(*Selector)

// WithTenantName sets the tenant name returned as the fairness ID of selected subscriptions.
func WithTenantName(name string) SelectorOption {
	return func(s *Selector) { s.tenantName = name }
}

// WithSubscriptionNamespace restricts administrative resolution to the namespace
// watched by this API instance. The informer is already namespace-scoped; this is
// an additional guard for callers that provide a broader test lister.
func WithSubscriptionNamespace(namespace string) SelectorOption {
	return func(s *Selector) { s.subscriptionNamespace = namespace }
}

// WithGuardrailPlanResolver enables effective guardrail selection for
// successful model selections.
func WithGuardrailPlanResolver(resolver GuardrailPlanResolver) SelectorOption {
	return func(s *Selector) { s.guardrailResolver = resolver }
}

// NewSelector creates a new subscription selector.
// modelLister is optional; when provided, model refs in list responses are enriched with displayName and description.
func NewSelector(log *logger.Logger, lister Lister, modelLister models.MaaSModelRefLister, accessChecker ModelAccessChecker, opts ...SelectorOption) *Selector {
	if log == nil {
		log = logger.Production()
	}
	s := &Selector{
		lister:        lister,
		modelLister:   modelLister,
		accessChecker: accessChecker,
		logger:        log,
	}
	if provider, ok := accessChecker.(authpolicy.SubjectInventoryProvider); ok {
		s.subjectInventory = provider
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// authorizedModels evaluates MaaSAuthPolicy once for a request. A nil map with
// no error means authorization filtering is not configured; a non-nil empty
// map means the evaluation succeeded but authorized no models.
func (s *Selector) authorizedModels(groups []string, username string) (map[authpolicy.ModelKey]bool, error) {
	if s.accessChecker == nil {
		return nil, nil
	}
	authorized, err := s.accessChecker.AuthorizedModels(groups, username)
	if err != nil {
		return nil, fmt.Errorf("failed to determine authorized models: %w", err)
	}
	if authorized == nil {
		return nil, errors.New("failed to determine authorized models: checker returned nil")
	}
	return authorized, nil
}

// buildModelIndex builds a lookup map keyed by "namespace/name" from the MaaSModelRef cache.
// Called once per loadSubscriptions to avoid repeated List() calls for every model ref.
// Returns nil when the lister is nil or the List() call fails.
func (s *Selector) buildModelIndex() map[string]*unstructured.Unstructured {
	if s.modelLister == nil {
		return nil
	}
	items, err := s.modelLister.List()
	if err != nil {
		s.logger.Error("failed to list MaaSModelRefs for model ref enrichment", "error", err)
		return nil
	}
	index := make(map[string]*unstructured.Unstructured, len(items))
	for _, u := range items {
		key := u.GetNamespace() + "/" + u.GetName()
		index[key] = u
	}
	return index
}

// A model can have a different MaaSModelRef in each subscription. Keep the
// caller's spelling for denials and resolve service paths before filtering refs.
type modelRequest struct {
	client          string
	model           string
	serviceRefs     map[string]string // namespace/ref to resolved tenant for this service
	externalTenants map[string]bool   // tenants serving an ExternalModel at this path
}

// resolveModelRequest uses the same snapshot as subscription enrichment.
// Body aliases can contain slashes. A known alias, even a shared one, must
// never be reinterpreted as a service path.
func resolveModelRequest(index map[string]*unstructured.Unstructured, client string) modelRequest {
	req := modelRequest{client: client, model: client}
	if client == "" {
		return req
	}
	ns, service, pair := strings.Cut(client, "/")
	pair = pair && ns != "" && service != "" && !strings.Contains(service, "/")
	if pair {
		req.serviceRefs = make(map[string]string)
		req.externalTenants = make(map[string]bool)
	}
	var resolved string
	for key, u := range index {
		alias, _, _ := unstructured.NestedString(u.Object, "status", "resolvedModelAlias")
		if alias == client {
			if resolved != "" {
				// Leave shared aliases to findModelRef in the caller's subscription.
				return modelRequest{client: client, model: client}
			}
			resolved = key
		}
		if !pair || resolved != "" || u.GetNamespace() != ns {
			continue
		}
		kind, _, _ := unstructured.NestedString(u.Object, "spec", "modelRef", "kind")
		switch kind {
		case modelRefLLMISvc, modelRefLLMISvcLegacy:
			name, _, _ := unstructured.NestedString(u.Object, "spec", "modelRef", "name")
			if name == service {
				tenant, _, _ := unstructured.NestedString(u.Object, "status", "resolvedTenantRef")
				req.serviceRefs[key] = tenant
			}
		case modelRefExternalModel:
			// An external route can claim the same path even when the
			// subscription does not include its ref. The cache spans tenants.
			if alias == service {
				tenant, _, _ := unstructured.NestedString(u.Object, "status", "resolvedTenantRef")
				req.externalTenants[tenant] = true
			}
		}
	}
	if resolved != "" {
		return modelRequest{client: client, model: resolved}
	}
	return req
}

// forSubscription returns false on a conflicting path. Filtering first
// could make an ambiguous pair look unique to a less privileged caller.
func (req modelRequest) forSubscription(sub *subscription) (string, bool) {
	if len(req.serviceRefs) == 0 {
		return req.model, true
	}
	ns, name, _ := strings.Cut(req.model, "/")
	var match string
	for _, ref := range sub.ModelRefs {
		if ref.Namespace != ns {
			continue
		}
		key := ns + "/" + ref.Name
		if _, ok := req.serviceRefs[key]; !ok {
			continue
		}
		if match != "" && match != key {
			return "", false
		}
		match = key
	}
	if match == "" || match == req.model {
		return req.model, true
	}
	if req.externalTenants[req.serviceRefs[match]] {
		return "", false
	}
	// A different ref already claiming this path cannot be substituted.
	for _, ref := range sub.ModelRefs {
		if ref.Namespace == ns && (ref.Name == name || ref.ModelName == name) && ns+"/"+ref.Name != match {
			return "", false
		}
	}
	return match, true
}

// subscription represents a parsed MaaSSubscription for selection.
type subscription struct {
	Object                   *unstructured.Unstructured
	Name                     string
	Namespace                string
	DisplayName              string
	Description              string
	Groups                   []string
	Users                    []string
	Priority                 int32
	MaxLimit                 int64
	InferencePriorityClass   string
	AssociatedOrganizationID string
	OrganizationID           string
	CostCenter               string
	Labels                   map[string]string
	Headers                  map[string][]string
	ModelRefs                []ModelRefInfo
	Phase                    string                 // derived from the Ready condition, see phaseFromReady
	Ready                    bool                   // computed from status.conditions Ready condition
	DeletionTimestamp        *string                // metadata.deletionTimestamp (set when being deleted)
	TokenRateLimitStatuses   []TokenRateLimitStatus // per-model TRLP status from status.tokenRateLimitStatuses
	UseShortRateLimitID      bool                   // status.rateLimitIdentity=short
	SubscriptionIdentityID   string                 // status.subscriptionIdentityId
	Objectives               map[string]string      // "namespace/name" of a model -> InferenceObjective name, from status.flowControlStatuses
}

// GetAllAccessible returns all subscriptions the user has access to.
func (s *Selector) GetAllAccessible(groups []string, username string) ([]*SelectResponse, error) {
	if len(groups) == 0 && username == "" {
		return nil, errors.New("either groups or username must be provided")
	}

	subscriptions, err := s.loadSubscriptions()
	if err != nil {
		return nil, fmt.Errorf("failed to load subscriptions: %w", err)
	}

	accessible := make([]*SelectResponse, 0, len(subscriptions))
	for _, sub := range subscriptions {
		// Check user access
		if !userHasAccess(&sub, username, groups) {
			continue
		}

		// Only Active and Degraded subscriptions contribute to the default model list.
		if sub.Phase != PhaseActive && sub.Phase != PhaseDegraded {
			continue
		}

		// Exclude subscriptions being deleted
		if subscriptionIsDeleting(&sub) {
			continue
		}

		accessible = append(accessible, toResponse(&sub))
	}

	if s.accessChecker != nil {
		authorizedSet, err := s.authorizedModels(groups, username)
		if err != nil {
			return nil, err
		}
		filtered := accessible[:0]
		for _, sub := range accessible {
			sub.ModelRefs = filterAuthorizedModels(sub.ModelRefs, authorizedSet)
			if len(sub.ModelRefs) > 0 {
				filtered = append(filtered, sub)
			}
		}
		accessible = filtered
	}

	// Sort for deterministic ordering
	sort.Slice(accessible, func(i, j int) bool {
		return accessible[i].Name < accessible[j].Name
	})

	return accessible, nil
}

func isResolvedModelAuthorized(sub *subscription, requestedModel string, authorizedSet map[authpolicy.ModelKey]bool) bool {
	if requestedModel == "" {
		return true
	}
	if authorizedSet == nil {
		return false
	}
	// An exact namespace/name pair identifies the routed model — the same
	// precedence findModelRef documents. Never substitute an alias carrier
	// for it, even when the exact ref is unauthorized.
	if ns, name, ok := strings.Cut(requestedModel, "/"); ok {
		for i := range sub.ModelRefs {
			if sub.ModelRefs[i].Namespace == ns && sub.ModelRefs[i].Name == name {
				return authorizedSet[authpolicy.ModelKey{Namespace: ns, Name: name}]
			}
		}
	}
	sub = authorizedSelectionSubscription(sub, authorizedSet)
	ref := findModelRef(sub, requestedModel)
	if ref == nil {
		return false
	}
	return authorizedSet[authpolicy.ModelKey{Namespace: ref.Namespace, Name: ref.Name}]
}

func (s *Selector) buildAuthorizedResponse(sub *subscription, requestedModel string, authorizedSet map[authpolicy.ModelKey]bool) (*SelectResponse, error) {
	// Response construction and health checks resolve within the authorized
	// subset, but the authorization decision itself must see the full
	// subscription: filtering first would let an authorized alias carrier
	// substitute for an unauthorized exact namespace/name reference.
	selectionSub := authorizedSelectionSubscription(sub, authorizedSet)
	resp := s.toResponseWithResolvedModel(selectionSub, requestedModel)
	resp.AccessAllowed = isResolvedModelAuthorized(sub, requestedModel, authorizedSet)
	if authorizedSet != nil {
		resp.ModelRefs = filterAuthorizedModels(resp.ModelRefs, authorizedSet)
	}
	if authorizedSet == nil || resp.AccessAllowed || requestedModel == "" {
		if err := checkModelHealth(selectionSub, requestedModel); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// ListInventory returns the owner-visible and organization-admin inventory.
// Owner-only output preserves inference filtering; admin-only output uses the
// complete configured model refs and never consults inference authorization.
func (s *Selector) ListInventory(
	groups []string,
	username string,
	identity *token.VerifiedIdentity,
) ([]SubscriptionInfo, error) {
	if identity == nil {
		return s.listOwnerInventory(groups, username)
	}

	subscriptions, err := s.loadInventorySubscriptions()
	if err != nil {
		return nil, fmt.Errorf("failed to load subscriptions for inventory: %w", err)
	}

	adminOrganizationIDs := administeredOrganizationIDs(subscriptions, identity)

	var authorizedModels map[authpolicy.ModelKey]bool
	if hasOwnerInventoryCandidates(subscriptions, username, groups, identity) {
		authorizedModels, err = s.authorizedModels(groups, username)
		if err != nil {
			return nil, err
		}
	}

	adminInventories, err := s.buildAdminInventories(subscriptions, adminOrganizationIDs)
	if err != nil {
		return nil, err
	}

	return s.buildInventoryResponse(subscriptions, username, groups, identity, adminInventories, authorizedModels), nil
}

func (s *Selector) listOwnerInventory(groups []string, username string) ([]SubscriptionInfo, error) {
	accessible, err := s.GetAllAccessible(groups, username)
	if err != nil {
		return nil, err
	}
	result := make([]SubscriptionInfo, len(accessible))
	for index, sub := range accessible {
		result[index] = ResponseToSubscriptionInfo(sub)
	}
	return result, nil
}

func administeredOrganizationIDs(
	subscriptions []subscription,
	identity *token.VerifiedIdentity,
) map[string]struct{} {
	adminOrganizationIDs := make(map[string]struct{})
	for index := range subscriptions {
		organizationID := administeredOrganizationID(&subscriptions[index], identity)
		if organizationID != "" {
			adminOrganizationIDs[organizationID] = struct{}{}
		}
	}
	return adminOrganizationIDs
}

func administeredOrganizationID(sub *subscription, identity *token.VerifiedIdentity) string {
	if sub.AssociatedOrganizationID == "" {
		return ""
	}
	organizationID, err := canonicalOrganizationID(sub.AssociatedOrganizationID)
	if err != nil || !identityHasOrganizationAdmin(identity, organizationID) {
		return ""
	}
	return organizationID
}

func hasOwnerInventoryCandidates(
	subscriptions []subscription,
	username string,
	groups []string,
	identity *token.VerifiedIdentity,
) bool {
	for index := range subscriptions {
		sub := &subscriptions[index]
		if userHasAccess(sub, username, groups) &&
			administeredOrganizationID(sub, identity) == "" &&
			ownerInventoryVisible(sub) {
			return true
		}
	}
	return false
}

func ownerInventoryVisible(sub *subscription) bool {
	return (sub.Phase == PhaseActive || sub.Phase == PhaseDegraded) && !subscriptionIsDeleting(sub)
}

func (s *Selector) buildInventoryResponse(
	subscriptions []subscription,
	username string,
	groups []string,
	identity *token.VerifiedIdentity,
	adminInventories map[string]map[authpolicy.ModelKey]authpolicy.ModelAccessSubjects,
	authorizedModels map[authpolicy.ModelKey]bool,
) []SubscriptionInfo {
	result := make([]SubscriptionInfo, 0, len(subscriptions))
	seen := make(map[string]struct{}, len(subscriptions))
	for index := range subscriptions {
		sub := &subscriptions[index]
		key := sub.Namespace + "\x00" + sub.Name
		if _, duplicate := seen[key]; duplicate {
			continue
		}

		owner := userHasAccess(sub, username, groups)
		ownerVisible := owner && ownerInventoryVisible(sub)
		adminOrganizationID := administeredOrganizationID(sub, identity)
		if !ownerVisible && adminOrganizationID == "" {
			continue
		}

		info := ResponseToSubscriptionInfo(toResponse(sub))
		info.Namespace = sub.Namespace
		if owner && adminOrganizationID != "" {
			info.Roles = []string{"owner", "admin"}
		} else if adminOrganizationID != "" {
			info.Roles = []string{"admin"}
		}

		if adminOrganizationID != "" {
			info.OrganizationID = adminOrganizationID
			info.ModelRefs = modelRefSubjects(sub, adminInventories[adminOrganizationID])
			info.Owner = ownerInventory(info.ModelRefs)
		} else if s.accessChecker != nil {
			info.ModelRefs = filterAuthorizedModels(sub.ModelRefs, authorizedModels)
			if len(info.ModelRefs) == 0 {
				continue
			}
		}

		seen[key] = struct{}{}
		result = append(result, info)
	}

	sort.Slice(result, func(i, j int) bool {
		if result[i].Namespace != result[j].Namespace {
			return result[i].Namespace < result[j].Namespace
		}
		return result[i].SubscriptionIDHeader < result[j].SubscriptionIDHeader
	})
	return result
}

func (s *Selector) loadInventorySubscriptions() ([]subscription, error) {
	objects, err := s.lister.List()
	if err != nil {
		return nil, err
	}

	modelIndex := s.buildModelIndex()
	subscriptions := make([]subscription, 0, len(objects))
	for _, object := range objects {
		if s.subscriptionNamespace != "" && object.GetNamespace() != s.subscriptionNamespace {
			continue
		}
		parsed, err := parseSubscription(object)
		if err != nil {
			s.logger.Warn("Failed to parse subscription for inventory, skipping",
				"name", object.GetName(),
				"namespace", object.GetNamespace(),
				"error", err,
			)
			continue
		}
		s.enrichModelRefs(parsed.ModelRefs, modelIndex)
		subscriptions = append(subscriptions, parsed)
	}
	return subscriptions, nil
}

func (s *Selector) buildAdminInventories(
	subscriptions []subscription,
	adminOrganizationIDs map[string]struct{},
) (map[string]map[authpolicy.ModelKey]authpolicy.ModelAccessSubjects, error) {
	inventories := make(map[string]map[authpolicy.ModelKey]authpolicy.ModelAccessSubjects, len(adminOrganizationIDs))
	if len(adminOrganizationIDs) == 0 {
		return inventories, nil
	}
	if s.subjectInventory == nil {
		return nil, errors.New("model-access subject inventory is unavailable")
	}

	modelRefsByOrganization := make(map[string][]authpolicy.ModelKey, len(adminOrganizationIDs))
	for index := range subscriptions {
		organizationID, err := canonicalOrganizationID(subscriptions[index].AssociatedOrganizationID)
		if err != nil {
			continue
		}
		if _, admin := adminOrganizationIDs[organizationID]; !admin {
			continue
		}
		for _, ref := range subscriptions[index].ModelRefs {
			if ref.Namespace == "" || ref.Name == "" {
				continue
			}
			modelRefsByOrganization[organizationID] = append(
				modelRefsByOrganization[organizationID],
				authpolicy.ModelKey{Namespace: ref.Namespace, Name: ref.Name},
			)
		}
	}

	for organizationID := range adminOrganizationIDs {
		inventory, err := s.subjectInventory.ModelAccessSubjects(modelRefsByOrganization[organizationID], organizationID)
		if err != nil {
			return nil, fmt.Errorf("failed to build model-access subject inventory: %w", err)
		}
		inventories[organizationID] = inventory
	}
	return inventories, nil
}

func modelRefSubjects(
	sub *subscription,
	inventory map[authpolicy.ModelKey]authpolicy.ModelAccessSubjects,
) []ModelRefInfo {
	ownerGroups := make(map[string]struct{}, len(sub.Groups))
	for _, group := range sub.Groups {
		ownerGroups[group] = struct{}{}
	}
	ownerUsers := make(map[string]struct{}, len(sub.Users))
	for _, user := range sub.Users {
		ownerUsers[user] = struct{}{}
	}

	result := make([]ModelRefInfo, len(sub.ModelRefs))
	for index, ref := range sub.ModelRefs {
		result[index] = ref
		subjects := inventory[authpolicy.ModelKey{Namespace: ref.Namespace, Name: ref.Name}]

		groups := make([]authpolicy.GroupReference, 0, len(subjects.Groups))
		for _, group := range subjects.Groups {
			if _, owner := ownerGroups[group.Name]; owner {
				groups = append(groups, group)
			}
		}
		users := make([]string, 0, len(subjects.Users))
		for _, user := range subjects.Users {
			if _, owner := ownerUsers[user]; owner {
				users = append(users, user)
			}
		}
		if len(groups) == 0 && len(users) == 0 {
			continue
		}

		sort.Slice(groups, func(i, j int) bool {
			return groups[i].Name < groups[j].Name
		})
		sort.Strings(users)
		result[index].Subjects = &SubjectInventory{Groups: groups, Users: users}
	}
	return result
}

func ownerInventory(
	refs []ModelRefInfo,
) *SubjectInventory {
	var groups []authpolicy.GroupReference
	var users []string
	for _, ref := range refs {
		if ref.Subjects == nil {
			continue
		}
		for _, group := range ref.Subjects.Groups {
			if !slices.ContainsFunc(groups, func(existing authpolicy.GroupReference) bool {
				return existing.Name == group.Name
			}) {
				groups = append(groups, group)
			}
		}
		for _, user := range ref.Subjects.Users {
			if !slices.Contains(users, user) {
				users = append(users, user)
			}
		}
	}
	if len(groups) == 0 && len(users) == 0 {
		return nil
	}

	sort.Slice(groups, func(i, j int) bool {
		return groups[i].Name < groups[j].Name
	})
	sort.Strings(users)
	return &SubjectInventory{Groups: groups, Users: users}
}

func filterAuthorizedModels(refs []ModelRefInfo, authorizedSet map[authpolicy.ModelKey]bool) []ModelRefInfo {
	out := make([]ModelRefInfo, 0, len(refs))
	for _, ref := range refs {
		if authorizedSet[authpolicy.ModelKey{Namespace: ref.Namespace, Name: ref.Name}] {
			out = append(out, ref)
		}
	}
	return out
}

// authorizedSelectionSubscription returns a shallow copy of sub whose
// ModelRefs are restricted to the authorized set, so alias resolution —
// findModelRef returns the first alias match — can only select refs the
// caller is authorized for. Without this filter, an unauthorized ref listed
// before an authorized one sharing the same client-facing name would falsely
// deny the request. Returns sub unchanged when authorization is
// unrestricted (nil set).
func authorizedSelectionSubscription(sub *subscription, authorizedSet map[authpolicy.ModelKey]bool) *subscription {
	if authorizedSet == nil {
		return sub
	}
	filtered := *sub
	filtered.ModelRefs = filterAuthorizedModels(sub.ModelRefs, authorizedSet)
	return &filtered
}

// selectExplicit handles the explicit subscription selection branch of Select.
// It supports both "namespace/name" and bare "name" formats.
func (s *Selector) selectExplicit(
	ctx context.Context,
	subscriptions []subscription,
	requestedSubscription, requestedSubscriptionIdentityID string,
	req modelRequest,
	username string,
	groups []string,
	authorizedSet map[authpolicy.ModelKey]bool,
) (*SelectResponse, error) {
	for _, sub := range subscriptions {
		if sub.Name != requestedSubscription && sub.Namespace+"/"+sub.Name != requestedSubscription {
			continue
		}
		if requestedSubscriptionIdentityID != "" && sub.SubscriptionIdentityID != requestedSubscriptionIdentityID {
			continue
		}
		if subscriptionIsDeleting(&sub) {
			continue
		}
		if !userHasAccess(&sub, username, groups) {
			return nil, &AccessDeniedError{Subscription: requestedSubscription}
		}
		model, ok := req.forSubscription(&sub)
		if !ok {
			return nil, &ModelAccessDeniedError{Subscription: requestedSubscription, Model: req.client}
		}
		if model != "" && authorizedSet == nil && !subscriptionIncludesModel(&sub, model) {
			return nil, &ModelNotInSubscriptionError{Subscription: requestedSubscription, Model: req.client}
		}
		return s.completeSelection(ctx, &sub, requestedSubscription, model, req.client, authorizedSet)
	}

	return nil, &SubscriptionNotFoundError{Subscription: requestedSubscription}
}

// Select implements the subscription selection logic.
// Returns the selected subscription or an error if none found.
// If requestedModel is provided, validates that the selected subscription includes that model.
func (s *Selector) Select(groups []string, username string, requestedSubscription string, requestedModel string) (*SelectResponse, error) {
	return s.SelectWithContext(context.Background(), groups, username, requestedSubscription, requestedModel)
}

// SelectWithContext selects a subscription and passes ctx to guardrail resolution.
func (s *Selector) SelectWithContext(ctx context.Context, groups []string, username string, requestedSubscription string, requestedModel string) (*SelectResponse, error) {
	return s.SelectWithIdentity(ctx, groups, username, requestedSubscription, "", requestedModel)
}

func (s *Selector) SelectWithIdentity(
	ctx context.Context,
	groups []string,
	username string,
	requestedSubscription string,
	requestedSubscriptionIdentityID string,
	requestedModel string,
) (*SelectResponse, error) {
	if len(groups) == 0 && username == "" {
		return nil, errors.New("either groups or username must be provided")
	}
	if requestedSubscriptionIdentityID != "" && requestedSubscription == "" {
		return nil, errors.New("requestedSubscription is required when requestedSubscriptionIdentityId is provided")
	}

	index := s.buildModelIndex()
	req := resolveModelRequest(index, requestedModel)
	subscriptions, err := s.loadSubscriptionsWithIndex(index)
	if err != nil {
		return nil, fmt.Errorf("failed to load subscriptions: %w", err)
	}

	if len(subscriptions) == 0 {
		return nil, &NoSubscriptionError{}
	}

	sortSubscriptionsByPriority(subscriptions)

	authorizedSet, err := s.authorizedModels(groups, username)
	if err != nil {
		return nil, err
	}

	if requestedSubscription != "" {
		return s.selectExplicit(
			ctx, subscriptions, requestedSubscription, requestedSubscriptionIdentityID,
			req, username, groups, authorizedSet,
		)
	}

	// Auto-selection may resolve the same path to a different ref in each subscription.
	var selected *subscription
	var selectedModel string
	var subNames []string
	modelMatched := false
	for i := range subscriptions {
		sub := &subscriptions[i]
		if subscriptionIsDeleting(sub) || !userHasAccess(sub, username, groups) {
			continue
		}
		model, ok := req.forSubscription(sub)
		if !ok {
			continue
		}
		// Shared aliases may only be unambiguous in the authorized subset.
		if model != "" && !subscriptionIncludesModel(sub, model) &&
			!subscriptionIncludesModel(authorizedSelectionSubscription(sub, authorizedSet), model) {
			continue
		}
		modelMatched = true
		if model != "" && authorizedSet != nil && !isResolvedModelAuthorized(sub, model, authorizedSet) {
			continue
		}
		selected, selectedModel = sub, model
		subNames = append(subNames, sub.Name)
	}
	if selected == nil {
		if modelMatched {
			return nil, &AccessDeniedError{}
		}
		return nil, &NoSubscriptionError{}
	}
	if len(subNames) == 1 {
		return s.completeSelection(ctx, selected, selected.Name, selectedModel, req.client, authorizedSet)
	}
	return nil, &MultipleSubscriptionsError{Subscriptions: subNames}
}

// completeSelection builds the response for the selected subscription. label
// names the subscription in a denial, which only explicit selection reaches:
// the caller's own reference.
func (s *Selector) completeSelection(
	ctx context.Context,
	sub *subscription,
	label, requestedModel, clientModel string,
	authorizedSet map[authpolicy.ModelKey]bool,
) (*SelectResponse, error) {
	response, err := s.buildAuthorizedResponse(sub, requestedModel, authorizedSet)
	// Without an authorized set (no access checker) a model request keeps the
	// fail-closed accessAllowed=false response.
	if err != nil || requestedModel == "" || authorizedSet == nil {
		return response, err
	}
	if !response.AccessAllowed {
		return nil, &ModelAccessDeniedError{Subscription: label, Model: clientModel}
	}
	// The body-routed model and guardrail resolution select within the
	// authorized subset, matching the reference the authorization decision
	// approved.
	selectionSub := authorizedSelectionSubscription(sub, authorizedSet)
	modelRef := findModelRef(selectionSub, requestedModel)
	response.BodyRoutedModel = bodyRoutedModel(modelRef)
	if s.guardrailResolver == nil {
		return response, nil
	}
	if modelRef == nil {
		return nil, &GuardrailResolutionError{cause: fmt.Errorf("selected model %q is not in subscription", requestedModel)}
	}
	model, err := s.modelByKey(modelRef.Namespace, modelRef.Name)
	if err != nil {
		return nil, &GuardrailResolutionError{cause: err}
	}
	checks, err := s.guardrailResolver.SelectedChecks(ctx, sub.Object, model)
	if err != nil {
		return nil, &GuardrailResolutionError{cause: err}
	}
	response.SelectedGuardrailChecks = &checks
	return response, nil
}

// bodyRoutedModel returns SelectResponse.BodyRoutedModel for ref.
func bodyRoutedModel(ref *ModelRefInfo) *string {
	if ref != nil && ref.Source == "internal" {
		return nil
	}
	name := ""
	if ref != nil && ref.Source == "external" {
		name = ref.ModelName
	}
	return &name
}

// GuardrailResolutionError indicates that an authorized model's effective
// guardrail selection could not be resolved.
type GuardrailResolutionError struct {
	cause error
}

func (e *GuardrailResolutionError) Error() string {
	return "selected guardrails could not be resolved"
}

func (e *GuardrailResolutionError) Unwrap() error {
	return e.cause
}

// modelByKey looks up one MaaSModelRef, using a direct cache Get when the
// lister supports it and falling back to a List scan otherwise.
func (s *Selector) modelByKey(namespace, name string) (*unstructured.Unstructured, error) {
	if s.modelLister == nil {
		return nil, errors.New("MaaSModelRef lister is not configured")
	}
	if getter, ok := s.modelLister.(ResourceGetter); ok {
		item, err := getter.Get(namespace, name)
		if err != nil {
			return nil, fmt.Errorf("get MaaSModelRef %s/%s: %w", namespace, name, err)
		}
		return item, nil
	}
	items, err := s.modelLister.List()
	if err != nil {
		return nil, fmt.Errorf("list MaaSModelRefs: %w", err)
	}
	for _, item := range items {
		if item.GetNamespace() == namespace && item.GetName() == name {
			return item, nil
		}
	}
	return nil, fmt.Errorf("MaaSModelRef %s/%s not found", namespace, name)
}

// SelectHighestPriority returns the accessible subscription with highest spec.priority
// (then max token limit desc, then name asc for deterministic ties).
func (s *Selector) SelectHighestPriority(groups []string, username string) (*SelectResponse, error) {
	if len(groups) == 0 && username == "" {
		return nil, errors.New("either groups or username must be provided")
	}

	subscriptions, err := s.loadSubscriptions()
	if err != nil {
		return nil, fmt.Errorf("failed to load subscriptions: %w", err)
	}

	if len(subscriptions) == 0 {
		return nil, &NoSubscriptionError{}
	}

	var accessible []subscription
	for _, sub := range subscriptions {
		if subscriptionIsDeleting(&sub) {
			continue
		}
		if userHasAccess(&sub, username, groups) {
			accessible = append(accessible, sub)
		}
	}

	if len(accessible) == 0 {
		return nil, &NoSubscriptionError{}
	}

	sortSubscriptionsByPriority(accessible)
	resp := toResponse(&accessible[0])
	if s.accessChecker != nil {
		authorizedSet, err := s.authorizedModels(groups, username)
		if err != nil {
			return nil, err
		}
		resp.ModelRefs = filterAuthorizedModels(resp.ModelRefs, authorizedSet)
	}
	return resp, nil
}

// LookupSubscription returns one local subscription without applying user
// authorization. It is used to compare an API key's immutable identity binding
// with the subscription incarnation currently present in this cluster.
func (s *Selector) LookupSubscription(namespace, name string) (*SelectResponse, error) {
	if s.subscriptionNamespace != "" && namespace != s.subscriptionNamespace {
		return nil, fmt.Errorf("subscription namespace %q is not served by this selector", namespace)
	}
	subscriptions, err := s.loadSubscriptions()
	if err != nil {
		return nil, fmt.Errorf("failed to load subscriptions: %w", err)
	}
	for index := range subscriptions {
		sub := &subscriptions[index]
		if sub.Namespace == namespace && sub.Name == name {
			return toResponse(sub), nil
		}
	}
	return nil, &SubscriptionNotFoundError{Subscription: namespace + "/" + name}
}

func subscriptionIsDeleting(sub *subscription) bool {
	return sub != nil && sub.DeletionTimestamp != nil
}

// loadSubscriptions fetches and parses MaaSSubscription resources.
func (s *Selector) loadSubscriptions() ([]subscription, error) {
	return s.loadSubscriptionsWithIndex(s.buildModelIndex())
}

func (s *Selector) loadSubscriptionsWithIndex(modelIndex map[string]*unstructured.Unstructured) ([]subscription, error) {
	objects, err := s.lister.List()
	if err != nil {
		return nil, err
	}

	subscriptions := make([]subscription, 0, len(objects))
	for _, obj := range objects {
		sub, err := parseSubscription(obj)
		if err != nil {
			s.logger.Warn("Failed to parse subscription, skipping",
				"name", obj.GetName(),
				"namespace", obj.GetNamespace(),
				"error", err,
			)
			continue
		}
		s.enrichModelRefs(sub.ModelRefs, modelIndex)
		sub.Object = obj
		subscriptions = append(subscriptions, sub)
	}

	return subscriptions, nil
}

// enrichModelRefs populates DisplayName and Description on each ModelRefInfo by looking up
// the corresponding MaaSModelRef in the pre-built index.
func (s *Selector) enrichModelRefs(refs []ModelRefInfo, index map[string]*unstructured.Unstructured) {
	if index == nil {
		return
	}
	for i := range refs {
		key := refs[i].Namespace + "/" + refs[i].Name
		if u, ok := index[key]; ok {
			if annotations := u.GetAnnotations(); annotations != nil {
				refs[i].DisplayName = annotations[constant.AnnotationDisplayName]
				refs[i].Description = annotations[constant.AnnotationDescription]
			}
			kind, _, _ := unstructured.NestedString(u.Object, "spec", "modelRef", "kind")
			switch kind {
			case modelRefExternalModel:
				refs[i].Source = "external"
			case modelRefLLMISvc, modelRefLLMISvcLegacy:
				refs[i].Source = "internal"
			}
			if alias, ok, _ := unstructured.NestedString(u.Object, "status", "resolvedModelAlias"); ok && alias != "" {
				refs[i].ModelName = alias
			}
		}
	}
}

// parseSubscription extracts subscription data from unstructured object.
func parseSubscription(obj *unstructured.Unstructured) (subscription, error) {
	spec, found, err := unstructured.NestedMap(obj.Object, "spec")
	if err != nil || !found {
		return subscription{}, errors.New("spec not found")
	}

	sub := subscription{
		Name:      obj.GetName(),
		Namespace: obj.GetNamespace(),
	}

	if err := parseSubscriptionAnnotations(obj, &sub); err != nil {
		return subscription{}, err
	}
	parseSubscriptionRateLimitIdentity(obj, &sub)

	if subscriptionIdentityID, found, _ := unstructured.NestedString(obj.Object, "status", "subscriptionIdentityId"); found {
		sub.SubscriptionIdentityID = strings.TrimSpace(subscriptionIdentityID)
	}

	parseSubscriptionOwner(spec, &sub)

	// Parse priority
	if priority, found, _ := unstructured.NestedInt64(spec, "priority"); found {
		if priority >= 0 && priority <= 2147483647 {
			sub.Priority = int32(priority)
		}
	}

	sub.InferencePriorityClass = parseInferencePriorityClass(spec)

	// Parse modelRefs
	if modelRefs, found, _ := unstructured.NestedSlice(spec, "modelRefs"); found {
		for _, modelRef := range modelRefs {
			if modelMap, ok := modelRef.(map[string]any); ok {
				ref := parseModelRef(modelMap)
				if ref.Unlimited {
					// The priority tie-break prefers the most generous subscription.
					sub.MaxLimit = math.MaxInt64
				}
				for _, trl := range ref.TokenRateLimits {
					if trl.Limit > sub.MaxLimit {
						sub.MaxLimit = trl.Limit
					}
				}
				sub.ModelRefs = append(sub.ModelRefs, ref)
			}
		}
	}

	// Parse tokenMetadata
	parseTokenMetadata(spec, &sub)

	// Parse the stable administrative organization association. This remains
	// independent from tokenMetadata.organizationId, which is attribution data.
	if organization, found, _ := unstructured.NestedMap(spec, "organization"); found {
		if organizationID, ok := organization["id"].(string); ok {
			sub.AssociatedOrganizationID = organizationID
		}
	}

	parseSubscriptionStatus(obj, &sub)

	// Parse metadata.deletionTimestamp
	if metadata := obj.Object["metadata"]; metadata != nil {
		if metadataMap, ok := metadata.(map[string]any); ok {
			if deletionTimestamp, ok := metadataMap["deletionTimestamp"].(string); ok && deletionTimestamp != "" {
				sub.DeletionTimestamp = &deletionTimestamp
			}
		}
	}

	return sub, nil
}

func parseSubscriptionAnnotations(obj *unstructured.Unstructured, sub *subscription) error {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		return nil
	}
	sub.DisplayName = annotations[constant.AnnotationDisplayName]
	sub.Description = annotations[constant.AnnotationDescription]
	headers, err := parseSubscriptionHeaders(annotations[constant.AnnotationSubscriptionHeaders])
	if err != nil {
		return fmt.Errorf("parse subscription headers annotation: %w", err)
	}
	sub.Headers = headers
	return nil
}

func parseSubscriptionRateLimitIdentity(obj *unstructured.Unstructured, sub *subscription) {
	identity, _, _ := unstructured.NestedString(obj.Object, "spec", "rateLimitIdentity")
	if identity == "" {
		identity, _, _ = unstructured.NestedString(obj.Object, "status", "rateLimitIdentity")
	}
	if identity == "" {
		if annotations := obj.GetAnnotations(); annotations != nil {
			identity = annotations[constant.AnnotationRateLimitIdentity]
		}
	}
	sub.UseShortRateLimitID = UsesShortRateLimitID(identity)
}

func parseSubscriptionOwner(spec map[string]any, sub *subscription) {
	owner, found, _ := unstructured.NestedMap(spec, "owner")
	if !found {
		return
	}
	if groupsRaw, found, _ := unstructured.NestedSlice(owner, "groups"); found {
		for _, group := range groupsRaw {
			groupMap, ok := group.(map[string]any)
			if !ok {
				continue
			}
			name, ok := groupMap["name"].(string)
			if !ok {
				continue
			}
			sub.Groups = append(sub.Groups, name)
		}
	}
	if users, found, _ := unstructured.NestedStringSlice(owner, "users"); found {
		sub.Users = users
	}
}

func parseSubscriptionStatus(obj *unstructured.Unstructured, sub *subscription) {
	readyStatus, reason := models.ReadyCondition(obj)
	sub.Ready = readyStatus == metav1.ConditionTrue
	sub.Phase = phaseFromReady(readyStatus, reason)

	status, found, _ := unstructured.NestedMap(obj.Object, "status")
	if !found {
		return
	}
	parseFlowControlStatuses(status, sub)
	parseTokenRateLimitStatuses(status, sub)
}

func parseTokenRateLimitStatuses(status map[string]any, sub *subscription) {
	statuses, found, _ := unstructured.NestedSlice(status, "tokenRateLimitStatuses")
	if !found {
		return
	}
	for _, statusRaw := range statuses {
		statusMap, ok := statusRaw.(map[string]any)
		if !ok {
			continue
		}
		sub.TokenRateLimitStatuses = append(sub.TokenRateLimitStatuses, parseTokenRateLimitStatus(statusMap))
	}
}

func parseTokenRateLimitStatus(statusMap map[string]any) TokenRateLimitStatus {
	status := TokenRateLimitStatus{}
	status.Model, _ = statusMap["model"].(string)
	status.Name, _ = statusMap["name"].(string)
	status.Namespace, _ = statusMap["namespace"].(string)
	status.Ready, _ = statusMap["ready"].(bool)
	status.Reason, _ = statusMap["reason"].(string)
	status.Message, _ = statusMap["message"].(string)
	return status
}

// parseModelRef extracts a ModelRefInfo from an unstructured model ref map.
// flowControlReasonObjectiveConflict is the MaaSSubscription flow-control reason for an
// objective name held by an object not managed for the subscription.
const flowControlReasonObjectiveConflict = "ObjectiveConflict"

// parseFlowControlStatuses reads the objective name of each model from
// status.flowControlStatuses. Names held by a foreign object are skipped, so its priority
// is never applied.
func parseFlowControlStatuses(status map[string]any, sub *subscription) {
	statuses, found, _ := unstructured.NestedSlice(status, "flowControlStatuses")
	if !found {
		return
	}
	for _, raw := range statuses {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		namespace, _ := m["namespace"].(string)
		name, _ := m["name"].(string)
		objective, _ := m["objectiveName"].(string)
		reason, _ := m["reason"].(string)
		if name == "" || objective == "" || reason == flowControlReasonObjectiveConflict {
			continue
		}
		if sub.Objectives == nil {
			sub.Objectives = make(map[string]string)
		}
		sub.Objectives[namespace+"/"+name] = objective
	}
}

func parseModelRef(modelMap map[string]any) ModelRefInfo {
	ref := ModelRefInfo{}
	if name, ok := modelMap["name"].(string); ok {
		ref.Name = name
	}
	if ns, ok := modelMap["namespace"].(string); ok {
		ref.Namespace = ns
	}
	if limits, found, _ := unstructured.NestedSlice(modelMap, "tokenRateLimits"); found {
		for _, limitRaw := range limits {
			if limitMap, ok := limitRaw.(map[string]any); ok {
				trl := TokenRateLimit{}
				if limit, ok := limitMap["limit"].(int64); ok {
					trl.Limit = limit
				}
				if window, ok := limitMap["window"].(string); ok {
					trl.Window = window
				}
				ref.TokenRateLimits = append(ref.TokenRateLimits, trl)
			}
		}
	}
	// The CRD makes unlimited and tokenRateLimits mutually exclusive. Should a ref
	// bypass that validation, the controller enforces the declared limits.
	if unlimited, ok := modelMap["unlimited"].(bool); ok && unlimited && len(ref.TokenRateLimits) == 0 {
		ref.Unlimited = true
	}
	if billingRate, found, _ := unstructured.NestedMap(modelMap, "billingRate"); found {
		br := &BillingRate{}
		if perToken, ok := billingRate["perToken"].(string); ok {
			br.PerToken = perToken
		}
		ref.BillingRate = br
	}
	return ref
}

// parseTokenMetadata extracts tokenMetadata fields from the spec into the subscription.
func parseTokenMetadata(spec map[string]any, sub *subscription) {
	metadata, found, _ := unstructured.NestedMap(spec, "tokenMetadata")
	if !found {
		return
	}
	if orgID, ok := metadata["organizationId"].(string); ok {
		sub.OrganizationID = orgID
	}
	if costCenter, ok := metadata["costCenter"].(string); ok {
		sub.CostCenter = costCenter
	}
	if labelsRaw, ok := metadata["labels"].(map[string]any); ok {
		sub.Labels = make(map[string]string)
		for k, v := range labelsRaw {
			if s, ok := v.(string); ok {
				sub.Labels[k] = s
			}
		}
	}
}

// effectiveOrganizationID returns the organization ID used for subscription
// attribution. A stable organization association is authoritative; legacy
// subscriptions without one retain tokenMetadata.organizationId.
func (sub subscription) effectiveOrganizationID() string {
	if sub.AssociatedOrganizationID != "" {
		return sub.AssociatedOrganizationID
	}
	return sub.OrganizationID
}

// userHasAccess checks if user/groups match subscription owner.
func userHasAccess(sub *subscription, username string, groups []string) bool {
	// Check username match
	if slices.Contains(sub.Users, username) {
		return true
	}

	// Check group match
	for _, subGroup := range sub.Groups {
		if slices.Contains(groups, subGroup) {
			return true
		}
	}

	return false
}

// subscriptionIncludesModel checks if the subscription's modelRefs includes the requested model.
// requestedModel is "namespace/name" or a raw model name (see findModelRef).
func subscriptionIncludesModel(sub *subscription, requestedModel string) bool {
	if requestedModel == "" {
		return true // no model specified, so subscription is valid
	}
	return findModelRef(sub, requestedModel) != nil
}

// findModelRef returns the subscription modelRef matching requestedModel, or
// nil if none matches. requestedModel is either a "namespace/name" pair or a
// raw model name (e.g. "claude-opus-4-8") matched against
// ModelRefInfo.ModelName — the ExternalModel's spec.modelName — or the CRD
// name. The raw path supports body-routed requests where X-Gateway-Model-Name
// holds the model name from the request body, not the CRD namespace/name.
// Raw model names may themselves contain "/", so alias matching runs even
// when the value parses as namespace/name.
//
// Matching precedence: the modelRef's own "namespace/name" pair first, then
// the pair's namespace plus the modelRef's resolved alias (ModelName), then
// the full raw value against the alias, then against the modelRef name. The
// pair-plus-alias step serves path-routed requests, which carry the
// client-facing model name — it differs from the modelRef name for renamed
// models and for per-tenant modelRefs serving one shared model. A pair whose
// alias matches several distinct modelRefs in the subscription fails closed:
// one client-facing identity claimed twice is ambiguous, and an arbitrary
// pick could authorize against the wrong modelRef's rate limits.
func findModelRef(sub *subscription, requestedModel string) *ModelRefInfo {
	parts := strings.SplitN(requestedModel, "/", 2)
	if len(parts) == 2 {
		for i := range sub.ModelRefs {
			if sub.ModelRefs[i].Namespace == parts[0] && sub.ModelRefs[i].Name == parts[1] {
				return &sub.ModelRefs[i]
			}
		}
		// Path-routed requests carry the client-facing model name as the
		// pair's name segment, but the modelRef may be named differently
		// (renamed models, per-tenant modelRefs for a shared model). Fall
		// back to the pair's namespace plus the modelRef's resolved alias,
		// which carries the client-facing name.
		var aliasMatch *ModelRefInfo
		for i := range sub.ModelRefs {
			ref := &sub.ModelRefs[i]
			if ref.ModelName == "" || ref.Namespace != parts[0] || ref.ModelName != parts[1] {
				continue
			}
			if aliasMatch != nil && aliasMatch.Name != ref.Name {
				return nil
			}
			aliasMatch = ref
		}
		if aliasMatch != nil {
			return aliasMatch
		}
	}
	for i := range sub.ModelRefs {
		if sub.ModelRefs[i].ModelName != "" && sub.ModelRefs[i].ModelName == requestedModel {
			return &sub.ModelRefs[i]
		}
		if sub.ModelRefs[i].Name == requestedModel {
			return &sub.ModelRefs[i]
		}
	}
	return nil
}

// checkModelHealth allows named key creation and model listing for Active,
// Degraded, Pending and Invalid subscriptions. Inference requires Active or
// Degraded and checks the requested model's rate limits for Degraded.
func checkModelHealth(sub *subscription, requestedModel string) error {
	if requestedModel == "" {
		if sub.Phase == "" {
			return &ModelUnhealthyError{
				Subscription: sub.Name,
				Phase:        sub.Phase,
				Reason:       "SubscriptionNotReady",
				Message:      "subscription is unreconciled (no Ready condition)",
			}
		}
		if sub.Phase == PhaseFailed {
			return &ModelUnhealthyError{
				Subscription: sub.Name,
				Phase:        sub.Phase,
				Reason:       "SubscriptionNotReady",
				Message:      "subscription is in Failed phase (cannot create API keys)",
			}
		}
		return nil
	}

	if sub.Phase != PhaseActive && sub.Phase != PhaseDegraded {
		phaseDisplay := sub.Phase
		if phaseDisplay == "" {
			phaseDisplay = "unreconciled"
		}
		return &ModelUnhealthyError{
			Subscription: sub.Name,
			Phase:        sub.Phase,
			Reason:       "SubscriptionNotReady",
			Message:      fmt.Sprintf("subscription is in %s phase (allowed: Active, Degraded)", phaseDisplay),
		}
	}

	// Active subscriptions are allowed without TRLP checks (already validated above)
	if sub.Phase != PhaseDegraded {
		return nil
	}

	// For Degraded subscriptions, verify rate limits can be enforced (if defined).
	// Resolve the requested model ("namespace/name" or a body-routed raw model
	// name) to its canonical subscription ref so alias requests get the same
	// TRLP check as namespace/name requests.
	ref := findModelRef(sub, requestedModel)
	if ref == nil {
		return &ModelUnhealthyError{
			Subscription: sub.Name,
			Phase:        sub.Phase,
			Reason:       "InvalidModelFormat",
			Message:      "requested model does not match any model in the subscription",
		}
	}

	// Unlimited models depend on their TRLP too: without it the gateway default
	// deny applies, which the user would see as an unexplained 429.
	needsTRLP := ref.Unlimited || len(ref.TokenRateLimits) > 0

	// If the model has no token budget at all, allow inference (no TRLP to check)
	if !needsTRLP {
		return nil
	}

	// Model is governed by a TRLP - verify it is ready
	for _, trlp := range sub.TokenRateLimitStatuses {
		if trlp.Model == ref.Name {
			if !trlp.Ready {
				return &ModelUnhealthyError{
					Subscription: sub.Name,
					Phase:        sub.Phase,
					Reason:       "RateLimitNotEnforced",
					Message:      "subscription rate limiting policies are not ready",
				}
			}
			// TRLP is ready - allow inference
			return nil
		}
	}

	// Model is governed by a TRLP but its status is missing - fail closed
	return &ModelUnhealthyError{
		Subscription: sub.Name,
		Phase:        sub.Phase,
		Reason:       "RateLimitNotEnforced",
		Message:      "subscription rate limiting policies are not ready",
	}
}

// findModelNamespaces returns all namespaces where the given model name appears in the subscription's modelRefs.
func (s subscription) findModelNamespaces(modelID string) []string {
	var namespaces []string
	for _, ref := range s.ModelRefs {
		if ref.Name == modelID {
			namespaces = append(namespaces, ref.Namespace)
		}
	}
	return namespaces
}

// sortSubscriptionsByPriority sorts in-place by priority desc, then maxLimit desc, then name asc.
func sortSubscriptionsByPriority(subs []subscription) {
	sort.SliceStable(subs, func(i, j int) bool {
		if subs[i].Priority != subs[j].Priority {
			return subs[i].Priority > subs[j].Priority
		}
		if subs[i].MaxLimit != subs[j].MaxLimit {
			return subs[i].MaxLimit > subs[j].MaxLimit
		}
		return subs[i].Name < subs[j].Name
	})
}

// ListAccessibleForModel returns subscriptions the user has access to
// that include the specified model in their modelRefs.
func (s *Selector) ListAccessibleForModel(username string, groups []string, modelID string) ([]SubscriptionInfo, error) {
	subscriptions, err := s.loadSubscriptions()
	if err != nil {
		return nil, fmt.Errorf("failed to load subscriptions: %w", err)
	}

	authorizedSet, err := s.authorizedModels(groups, username)
	if err != nil {
		return nil, err
	}

	result := []SubscriptionInfo{}
	for _, sub := range subscriptions {
		modelNamespaces := sub.findModelNamespaces(modelID)
		if !userHasAccess(&sub, username, groups) || len(modelNamespaces) == 0 {
			continue
		}

		if s.accessChecker != nil {
			authorized := false
			for _, ns := range modelNamespaces {
				if authorizedSet[authpolicy.ModelKey{Namespace: ns, Name: modelID}] {
					authorized = true
					break
				}
			}
			if !authorized {
				continue
			}
		}

		info := toSubscriptionInfo(&sub)
		if authorizedSet != nil {
			info.ModelRefs = filterAuthorizedModels(info.ModelRefs, authorizedSet)
		}
		result = append(result, info)
	}

	// Sort for deterministic ordering
	sort.Slice(result, func(i, j int) bool {
		return result[i].SubscriptionIDHeader < result[j].SubscriptionIDHeader
	})

	return result, nil
}

// toSubscriptionInfo converts internal subscription to a list response item.
func toSubscriptionInfo(sub *subscription) SubscriptionInfo {
	modelRefs := sub.ModelRefs
	if modelRefs == nil {
		modelRefs = []ModelRefInfo{}
	}
	info := SubscriptionInfo{
		SubscriptionIDHeader:    sub.Name,
		SubscriptionDescription: sub.Description,
		DisplayName:             sub.DisplayName,
		Priority:                sub.Priority,
		ModelRefs:               modelRefs,
		OrganizationID:          sub.effectiveOrganizationID(),
		CostCenter:              sub.CostCenter,
		Labels:                  sub.Labels,
	}
	return info
}

func inventoryOrganizationID(sub *SelectResponse) string {
	if sub.AssociatedOrganizationID != "" {
		return sub.AssociatedOrganizationID
	}
	return sub.OrganizationID
}

// ResponseToSubscriptionInfo converts a SelectResponse to a SubscriptionInfo.
func ResponseToSubscriptionInfo(sub *SelectResponse) SubscriptionInfo {
	modelRefs := sub.ModelRefs
	if modelRefs == nil {
		modelRefs = []ModelRefInfo{}
	}
	return SubscriptionInfo{
		SubscriptionIDHeader:    sub.Name,
		Namespace:               sub.Namespace,
		SubscriptionDescription: sub.Description,
		DisplayName:             sub.DisplayName,
		Priority:                sub.Priority,
		ModelRefs:               modelRefs,
		OrganizationID:          inventoryOrganizationID(sub),
		CostCenter:              sub.CostCenter,
		Labels:                  sub.Labels,
	}
}

// toResponse converts internal subscription to API response.
func toResponse(sub *subscription) *SelectResponse {
	modelRefs := sub.ModelRefs
	if modelRefs == nil {
		modelRefs = []ModelRefInfo{}
	}
	resp := &SelectResponse{
		Name:                     sub.Name,
		Namespace:                sub.Namespace,
		DisplayName:              sub.DisplayName,
		Description:              sub.Description,
		Priority:                 sub.Priority,
		ModelRefs:                modelRefs,
		OrganizationID:           sub.effectiveOrganizationID(),
		AssociatedOrganizationID: sub.AssociatedOrganizationID,
		CostCenter:               sub.CostCenter,
		Labels:                   sub.Labels,
		Headers:                  sub.Headers,
		Phase:                    sub.Phase,
		Ready:                    sub.Ready,
		SubscriptionIdentityID:   sub.SubscriptionIdentityID,
	}
	if sub.DeletionTimestamp != nil {
		resp.DeletionTimestamp = *sub.DeletionTimestamp
	}
	return resp
}

// toResponseWithResolvedModel converts a subscription and attaches the resolved
// MaaSModelRef identity (namespace/name) used for TokenRateLimitPolicy matching, and the
// flow-control objective and fairness ID for that model.
func (s *Selector) toResponseWithResolvedModel(sub *subscription, resolvedModel string) *SelectResponse {
	resp := toResponse(sub)
	resp.ResolvedModel = resolvedModel
	resp.FairnessID = s.tenantName
	resp.PriorityClass = effectiveInferencePriorityClass(sub)
	resp.IdentityResolutionOutcome = IdentityResolutionOutcomeSubscription
	if sub == nil {
		return resp
	}
	// TRLP limits are keyed on the modelref, not the requested identity: a
	// request carrying a client-facing alias (bare or as a pair's name
	// segment) must resolve to the matched ref's namespace/name so its rate
	// limits apply. An exact pair already equals the ref's identity.
	if ref := findModelRef(sub, resolvedModel); ref != nil {
		resolvedModel = ref.Namespace + "/" + ref.Name
		resp.ResolvedModel = resolvedModel
		resp.Objective = sub.Objectives[resolvedModel]
	}
	if sub.UseShortRateLimitID {
		resp.RateLimitID = RateLimitIDFor(sub.Namespace, sub.Name, resolvedModel)
	}
	return resp
}

func parseInferencePriorityClass(spec map[string]any) string {
	// Existing subscriptions predate this field and API-server defaulting may
	// not have rewritten their persisted spec. Treat every value other than
	// the explicit sheddable contract value as critical.
	if class, found, _ := unstructured.NestedString(spec, "inferencePriorityClass"); found &&
		class == InferencePriorityClassSheddable {
		return InferencePriorityClassSheddable
	}
	return InferencePriorityClassCritical
}

// effectiveInferencePriorityClass mirrors the CRD default without importing
// maas-controller's Go module. maas-api reads unstructured CRs, so an omitted
// field must behave identically to an explicitly critical field.
func effectiveInferencePriorityClass(sub *subscription) string {
	if sub == nil || sub.InferencePriorityClass != InferencePriorityClassSheddable {
		return InferencePriorityClassCritical
	}
	return InferencePriorityClassSheddable
}

// NoSubscriptionError indicates no matching subscription found.
type NoSubscriptionError struct{}

func (e *NoSubscriptionError) Error() string {
	return "no matching subscription found for user"
}

// SubscriptionNotFoundError indicates requested subscription doesn't exist.
type SubscriptionNotFoundError struct {
	Subscription string
}

func (e *SubscriptionNotFoundError) Error() string {
	return "requested subscription not found"
}

// AccessDeniedError indicates user doesn't have access to requested subscription.
type AccessDeniedError struct {
	Subscription string
}

func (e *AccessDeniedError) Error() string {
	return "access denied to requested subscription"
}

// MultipleSubscriptionsError indicates user has access to multiple subscriptions and must explicitly select one.
type MultipleSubscriptionsError struct {
	Subscriptions []string
}

func (e *MultipleSubscriptionsError) Error() string {
	return "user has access to multiple subscriptions, must specify subscription using X-MaaS-Subscription header"
}

// ModelNotInSubscriptionError indicates the requested model is not included in the subscription.
type ModelNotInSubscriptionError struct {
	Subscription string
	Model        string
}

func (e *ModelNotInSubscriptionError) Error() string {
	return fmt.Sprintf("subscription %s does not include model %s", e.Subscription, e.Model)
}

// ModelAccessDeniedError indicates the selected subscription lacks the requested
// model or MaaSAuthPolicy does not authorize the caller for it. Both cases give
// the same message, naming only the caller's own references.
type ModelAccessDeniedError struct {
	Subscription string
	Model        string
}

// echoSafeName matches a reference a denial can repeat. The gateway puts the
// message in a JSON string and its escaping does not double a backslash, so a
// caller-supplied value (the model may come from the body) with other
// characters is left out.
var echoSafeName = regexp.MustCompile(`^[A-Za-z0-9 ._:/@+=,~()-]{1,253}$`)

func (e *ModelAccessDeniedError) Error() string {
	model, subscription := "the requested model", "the selected subscription"
	if echoSafeName.MatchString(e.Model) {
		model = `model "` + e.Model + `"`
	}
	if echoSafeName.MatchString(e.Subscription) {
		subscription = `subscription "` + e.Subscription + `"`
	}
	return model + " is not available in " + subscription
}

// ModelUnhealthyError indicates the requested model is not healthy in a Degraded subscription.
// Note: Model field is intentionally omitted to prevent XSS attacks.
type ModelUnhealthyError struct {
	Subscription string
	Phase        string // Subscription phase for Authorino OPA evaluation
	Reason       string
	Message      string
}

func (e *ModelUnhealthyError) Error() string {
	return "requested model is unhealthy in subscription"
}
