package schemas

import "context"

// SpanEnrichmentFromContext reads the governance and identity dimensions a
// request was granted under. Returns nil when the context carries none.
//
// This is the single definition of the context-to-dimension mapping; both the
// typed record on the span and the span's attribute keys derive from it, so they
// cannot disagree. TestContextSpanAttributesCoverRegistry pins the emitted set to
// EnrichmentDims.
func SpanEnrichmentFromContext(ctx context.Context) *SpanEnrichment {
	if ctx == nil {
		return nil
	}
	e := &SpanEnrichment{}
	str := func(key BifrostContextKey) string {
		v, _ := ctx.Value(key).(string)
		return v
	}
	strs := func(key BifrostContextKey) []string {
		v, _ := ctx.Value(key).([]string)
		return v
	}

	e.VirtualKeyID = str(BifrostContextKeyGovernanceVirtualKeyID)
	e.VirtualKeyName = str(BifrostContextKeyGovernanceVirtualKeyName)
	e.SelectedKeyID = str(BifrostContextKeySelectedKeyID)
	e.SelectedKeyName = str(BifrostContextKeySelectedKeyName)
	e.RoutingRuleID = str(BifrostContextKeyGovernanceRoutingRuleID)
	e.RoutingRuleName = str(BifrostContextKeyGovernanceRoutingRuleName)
	e.TeamID = str(BifrostContextKeyGovernanceTeamID)
	e.TeamName = str(BifrostContextKeyGovernanceTeamName)
	e.CustomerID = str(BifrostContextKeyGovernanceCustomerID)
	e.CustomerName = str(BifrostContextKeyGovernanceCustomerName)
	e.BusinessUnitID = str(BifrostContextKeyGovernanceBusinessUnitID)
	e.BusinessUnitName = str(BifrostContextKeyGovernanceBusinessUnitName)
	e.ProjectID = str(BifrostContextKeyGovernanceProjectID)
	e.ProjectName = str(BifrostContextKeyGovernanceProjectName)
	e.PromptID = str(BifrostContextKeySelectedPromptID)
	e.PromptName = str(BifrostContextKeySelectedPromptName)
	e.PromptVersion = str(BifrostContextKeySelectedPromptVersion)
	e.UserID = str(BifrostContextKeyUserID)
	e.UserName = str(BifrostContextKeyUserName)
	e.UserEmail = str(BifrostContextKeyUserEmail)
	// Derived, not carried: the UA header is on the context, the classification is not.
	e.App = DetectAppFromUserAgent(str(BifrostContextKeyUserAgent))

	e.TeamIDs = strs(BifrostContextKeyGovernanceTeamIDs)
	e.TeamNames = strs(BifrostContextKeyGovernanceTeamNames)
	e.CustomerIDs = strs(BifrostContextKeyGovernanceCustomerIDs)
	e.CustomerNames = strs(BifrostContextKeyGovernanceCustomerNames)
	e.BusinessUnitIDs = strs(BifrostContextKeyGovernanceBusinessUnitIDs)
	e.BusinessUnitNames = strs(BifrostContextKeyGovernanceBusinessUnitNames)
	e.EntityIDs = spanEntityIDs(ctx, e)

	if fallbackIndex, ok := ctx.Value(BifrostContextKeyFallbackIndex).(int); ok {
		e.FallbackIndex = &fallbackIndex
	}
	return e
}

// ApplyToSpan attaches the dimensions to the span and writes their attribute
// keys. span.SetAttribute is nil-safe, so a nil span is a no-op.
func (e *SpanEnrichment) ApplyToSpan(span *Span) {
	if e == nil || span == nil {
		return
	}
	span.Enrichment = e

	// The virtual-key and selected-key names are emitted only alongside their
	// IDs, matching the paired writes this replaces.
	if e.VirtualKeyID != "" {
		span.SetAttribute(AttrBifrostVirtualKeyID, e.VirtualKeyID)
		span.SetAttribute(AttrBifrostVirtualKeyName, e.VirtualKeyName)
	}
	if e.SelectedKeyID != "" {
		span.SetAttribute(AttrBifrostSelectedKeyID, e.SelectedKeyID)
		span.SetAttribute(AttrBifrostSelectedKeyName, e.SelectedKeyName)
	}
	if e.RoutingRuleID != "" {
		span.SetAttribute(AttrBifrostRoutingRuleID, e.RoutingRuleID)
		span.SetAttribute(AttrBifrostRoutingRuleName, e.RoutingRuleName)
	}
	setSpanStr(span, AttrBifrostTeamID, e.TeamID)
	setSpanStr(span, AttrBifrostTeamName, e.TeamName)
	setSpanStr(span, AttrBifrostCustomerID, e.CustomerID)
	setSpanStr(span, AttrBifrostCustomerName, e.CustomerName)
	setSpanStr(span, AttrBifrostBusinessUnitID, e.BusinessUnitID)
	setSpanStr(span, AttrBifrostBusinessUnitName, e.BusinessUnitName)
	setSpanStr(span, AttrBifrostProjectID, e.ProjectID)
	setSpanStr(span, AttrBifrostProjectName, e.ProjectName)
	setSpanStr(span, AttrBifrostPromptID, e.PromptID)
	setSpanStr(span, AttrBifrostPromptName, e.PromptName)
	setSpanStr(span, AttrBifrostPromptVersion, e.PromptVersion)
	setSpanStr(span, AttrBifrostUserID, e.UserID)
	setSpanStr(span, AttrBifrostUserName, e.UserName)
	setSpanStr(span, AttrBifrostUserEmail, e.UserEmail)
	setSpanStr(span, AttrBifrostApp, e.App)

	setSpanStrs(span, AttrBifrostTeamIDs, e.TeamIDs)
	setSpanStrs(span, AttrBifrostTeamNames, e.TeamNames)
	setSpanStrs(span, AttrBifrostCustomerIDs, e.CustomerIDs)
	setSpanStrs(span, AttrBifrostCustomerNames, e.CustomerNames)
	setSpanStrs(span, AttrBifrostBusinessUnitIDs, e.BusinessUnitIDs)
	setSpanStrs(span, AttrBifrostBusinessUnitNames, e.BusinessUnitNames)
	setSpanStrs(span, AttrBifrostEntityIDs, e.EntityIDs)

	if e.FallbackIndex != nil {
		span.SetAttribute(AttrBifrostFallbackIndex, *e.FallbackIndex)
	}
}

// EnsureEnrichment returns the span's dimension set, creating it if the request
// context carried none.
func (s *Span) EnsureEnrichment() *SpanEnrichment {
	if s == nil {
		return nil
	}
	// Under the lock: Reset nils Enrichment on pool release, which races this.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Enrichment == nil {
		s.Enrichment = &SpanEnrichment{}
	}
	return s.Enrichment
}

// SetRetries records the attempt count on both the span attribute and the typed
// dimensions, creating the dimension set if the context carried none.
func (s *Span) SetRetries(attempts int) {
	if s == nil {
		return
	}
	if s.Enrichment == nil {
		s.Enrichment = &SpanEnrichment{}
	}
	s.Enrichment.Retries = attempts
	s.SetAttribute(AttrBifrostRetries, attempts)
}

func setSpanStr(span *Span, key, value string) {
	if value != "" {
		span.SetAttribute(key, value)
	}
}

func setSpanStrs(span *Span, key string, value []string) {
	if len(value) > 0 {
		span.SetAttribute(key, value)
	}
}

// EntityKey is how one organization record is named across types: "<entity_type>:<id>". Ids are only
// unique within a type, so the type travels with every id.
func EntityKey(entityType, id string) string {
	return entityType + ":" + id
}

// spanEntityIDs lists every record the request is attributed to: the full entity set governance
// stamped, plus the team, customer and business unit dimensions, so builds that stamp only those
// still name them. Each record appears once.
func spanEntityIDs(ctx context.Context, e *SpanEnrichment) []string {
	var out []string
	seen := map[string]struct{}{}
	add := func(entityType, id string) {
		if entityType == "" || id == "" {
			return
		}
		key := EntityKey(entityType, id)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	refs, _ := ctx.Value(BifrostContextKeyGovernanceEntities).([]EntityRef)
	for _, ref := range refs {
		add(ref.Type, ref.ID)
	}
	for _, set := range []struct {
		entityType string
		scalar     string
		ids        []string
	}{
		{EntityTypeTeam, e.TeamID, e.TeamIDs},
		{EntityTypeCustomer, e.CustomerID, e.CustomerIDs},
		{EntityTypeBusinessUnit, e.BusinessUnitID, e.BusinessUnitIDs},
	} {
		add(set.entityType, set.scalar)
		for _, id := range set.ids {
			add(set.entityType, id)
		}
	}
	return out
}
