package handlers

import (
	"fmt"
	"strings"

	"github.com/valyala/fasthttp"
)

// entityFilterParam is the repeated query parameter naming one organization record a log must be
// attributed to, as "<entity_type>:<id>". Repeats are ANDed.
const entityFilterParam = "entity"

// parseEntityFilter reads every entity=<type>:<id> parameter, once each. A value without both a
// type and an id is refused: dropped, it would widen the search it was meant to narrow.
func parseEntityFilter(args *fasthttp.Args) ([]string, error) {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range args.PeekMulti(entityFilterParam) {
		value := strings.TrimSpace(string(raw))
		entityType, id, ok := strings.Cut(value, ":")
		if !ok || strings.TrimSpace(entityType) == "" || strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("invalid %s %q: expected <entity_type>:<id>", entityFilterParam, value)
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out, nil
}

// ParseEntityFilterOrReject reads every entity=<type>:<id> parameter, answering 400 and returning
// false for a malformed one, for handlers outside this package that take the same filter.
func ParseEntityFilterOrReject(ctx *fasthttp.RequestCtx) ([]string, bool) {
	return parseEntityFilterOrReject(ctx)
}

// parseEntityFilterOrReject is parseEntityFilter for handlers that answer the 400 themselves.
func parseEntityFilterOrReject(ctx *fasthttp.RequestCtx) ([]string, bool) {
	entities, err := parseEntityFilter(ctx.QueryArgs())
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return nil, false
	}
	return entities, true
}
