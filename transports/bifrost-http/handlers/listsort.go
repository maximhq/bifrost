package handlers

import (
	"slices"
	"sort"
	"strings"

	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/valyala/fasthttp"
)

// The sort_by values every governance list with Budget and Rate Limits columns accepts.
const (
	SortBudgetUsed          = "budget_used"
	SortBudgetSpent         = "budget_spent"
	SortBudgetLimit         = "budget_limit"
	SortRateLimitUsed       = "rate_limit_used"
	SortRateLimitTokens     = "rate_limit_tokens"
	SortRateLimitRequests   = "rate_limit_requests"
	SortRateLimitTokenMax   = "rate_limit_token_limit"
	SortRateLimitRequestMax = "rate_limit_request_limit"
)

// IsUsageSort reports whether sortBy orders by budget or rate-limit usage.
func IsUsageSort(sortBy string) bool {
	switch sortBy {
	case SortBudgetUsed, SortBudgetSpent, SortBudgetLimit, SortRateLimitUsed, SortRateLimitTokens, SortRateLimitRequests,
		SortRateLimitTokenMax, SortRateLimitRequestMax:
		return true
	}
	return false
}

// ListSortKey is one row's position in a list sort. Rows without a value (Present false) go last in
// either direction; the rest compare by Primary, Secondary, then Text, case-insensitively.
type ListSortKey struct {
	Present            bool
	Primary, Secondary float64
	Text               string
}

// TextSortKey orders rows by text.
func TextSortKey(text string) ListSortKey {
	return ListSortKey{Present: true, Text: strings.ToLower(text)}
}

// NumberSortKey orders rows by a number.
func NumberSortKey(n float64) ListSortKey {
	return ListSortKey{Present: true, Primary: n}
}

// SortListRows orders rows by key, then by id so equal keys keep a stable order across pages.
func SortListRows[T any](rows []T, key func(*T) ListSortKey, id func(*T) string, desc bool) {
	keys := make([]ListSortKey, len(rows))
	for i := range rows {
		keys[i] = key(&rows[i])
	}
	idx := make([]int, len(rows))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(x, y int) bool {
		a, b := keys[idx[x]], keys[idx[y]]
		if a.Present != b.Present {
			return a.Present
		}
		if a.Primary != b.Primary {
			return (a.Primary < b.Primary) != desc
		}
		if a.Secondary != b.Secondary {
			return (a.Secondary < b.Secondary) != desc
		}
		if a.Text != b.Text {
			return (a.Text < b.Text) != desc
		}
		return id(&rows[idx[x]]) < id(&rows[idx[y]])
	})
	sorted := make([]T, len(rows))
	for i, j := range idx {
		sorted[i] = rows[j]
	}
	copy(rows, sorted)
}

// PageOf returns the rows in [offset, offset+limit). A limit of 0 or less returns the rest.
func PageOf[T any](rows []T, offset, limit int) []T {
	start := min(max(offset, 0), len(rows))
	end := len(rows)
	if limit > 0 {
		end = min(start+limit, len(rows))
	}
	return rows[start:end]
}

// UsageSortKey is a row's position in a usage sort, from the budgets and rate limits it shows.
// budget_used is the fullest budget's share of its limit plus any active override, then the most
// spent; budget_spent swaps the two; budget_limit is the largest limit with its override, then the
// most spent, comparing amounts across reset windows as they are. rate_limit_used is the fullest window's share across every
// rate limit; rate_limit_tokens and rate_limit_requests are the most used in that dimension, and
// rate_limit_token_limit and rate_limit_request_limit its largest max limit, then the most used. A
// dimension counts only with a positive max limit, the rule the Rate Limits cell draws bars by.
func UsageSortKey(budgets []configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit, sortBy string) ListSortKey {
	switch sortBy {
	case SortBudgetUsed, SortBudgetSpent, SortBudgetLimit:
		var key ListSortKey
		var used, spent, largest float64
		for i := range budgets {
			b := &budgets[i]
			key.Present = true
			limit := b.EffectiveMaxLimit()
			if limit > 0 {
				used = max(used, b.CurrentUsage/limit)
			}
			largest = max(largest, limit)
			spent = max(spent, b.CurrentUsage)
		}
		switch sortBy {
		case SortBudgetSpent:
			key.Primary, key.Secondary = spent, used
		case SortBudgetLimit:
			key.Primary, key.Secondary = largest, spent
		default:
			key.Primary, key.Secondary = used, spent
		}
		return key
	}
	var hasTokens, hasRequests bool
	var tokenShare, requestShare, tokens, requests, tokenMax, requestMax float64
	for _, rl := range rateLimits {
		if rl == nil {
			continue
		}
		if rl.TokenMaxLimit != nil && *rl.TokenMaxLimit > 0 {
			hasTokens = true
			tokens = max(tokens, float64(rl.TokenCurrentUsage))
			tokenShare = max(tokenShare, float64(rl.TokenCurrentUsage)/float64(*rl.TokenMaxLimit))
			tokenMax = max(tokenMax, float64(*rl.TokenMaxLimit))
		}
		if rl.RequestMaxLimit != nil && *rl.RequestMaxLimit > 0 {
			hasRequests = true
			requests = max(requests, float64(rl.RequestCurrentUsage))
			requestShare = max(requestShare, float64(rl.RequestCurrentUsage)/float64(*rl.RequestMaxLimit))
			requestMax = max(requestMax, float64(*rl.RequestMaxLimit))
		}
	}
	switch sortBy {
	case SortRateLimitTokens:
		return ListSortKey{Present: hasTokens, Primary: tokens, Secondary: tokenShare}
	case SortRateLimitRequests:
		return ListSortKey{Present: hasRequests, Primary: requests, Secondary: requestShare}
	case SortRateLimitTokenMax:
		return ListSortKey{Present: hasTokens, Primary: tokenMax, Secondary: tokens}
	case SortRateLimitRequestMax:
		return ListSortKey{Present: hasRequests, Primary: requestMax, Secondary: requests}
	}
	return ListSortKey{Present: hasTokens || hasRequests, Primary: max(tokenShare, requestShare), Secondary: min(tokenShare, requestShare)}
}

// listSortPageSize is the page size LoadAllPages reads with, the most the paginated stores return.
const listSortPageSize = 100

// LoadAllPages reads every row fetch returns, a page at a time, for a list that must sort rows the
// database cannot order. It returns the rows and the total fetch reported.
func LoadAllPages[T any](fetch func(offset, limit int) ([]T, int64, error)) ([]T, int64, error) {
	var all []T
	var total int64
	for offset := 0; ; offset += listSortPageSize {
		rows, count, err := fetch(offset, listSortPageSize)
		if err != nil {
			return nil, 0, err
		}
		total = count
		all = append(all, rows...)
		if len(rows) < listSortPageSize || int64(len(all)) >= count {
			return all, total, nil
		}
	}
}

// ListSortParams reads sort_by and the order parameter named orderParam, checking sort_by against
// allowed. ok is false, after a 400 is sent, when either is not recognised. desc is true only for
// "desc".
func ListSortParams(ctx *fasthttp.RequestCtx, orderParam string, allowed ...string) (sortBy string, desc bool, ok bool) {
	sortBy = strings.ToLower(strings.TrimSpace(string(ctx.QueryArgs().Peek("sort_by"))))
	if sortBy != "" && !slices.Contains(allowed, sortBy) {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid sort_by; expected one of: "+strings.Join(allowed, ", "))
		return "", false, false
	}
	switch order := strings.ToLower(strings.TrimSpace(string(ctx.QueryArgs().Peek(orderParam)))); order {
	case "", "asc":
	case "desc":
		desc = true
	default:
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid "+orderParam+"; expected one of: asc, desc")
		return "", false, false
	}
	return sortBy, desc, true
}

// UsageSortValues is the usage sort_by values, for a ListSortParams allow list.
var UsageSortValues = []string{
	SortBudgetUsed, SortBudgetSpent, SortBudgetLimit,
	SortRateLimitUsed, SortRateLimitTokens, SortRateLimitRequests, SortRateLimitTokenMax, SortRateLimitRequestMax,
}
