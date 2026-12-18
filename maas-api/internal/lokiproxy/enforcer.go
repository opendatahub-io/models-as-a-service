// Package lokiproxy implements a read-only Loki proxy that restricts every
// query to the caller's organization.
package lokiproxy

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	logqlv2 "github.com/observatorium/api/logql/v2"
	"github.com/prometheus/prometheus/model/labels"
)

const queryParam = "query"

// maxQueryLength preserves the removed Python proxy's request bound and
// prevents unbounded LogQL parsing work before Loki applies its own limits.
const maxQueryLength = 32 * 1024

// ErrInvalidQuery is returned when the client supplied a query that cannot be
// parsed as a LogQL expression. The caller is expected to surface it as a 400.
var ErrInvalidQuery = errors.New("invalid LogQL query")

// enforceQueryMatchers rewrites the "query" parameter in v so that every log
// query is restricted by the required authorization matchers.
//
// Query endpoints enforce every authorization matcher as a post-parse label
// filter. This preserves records whose identity fields are structured
// attributes rather than indexed stream labels. Label endpoints cannot apply
// post-parse filters, so tenant_name remains a stream-selector matcher there
// and requests requiring organization_id or user_id are rejected.
func enforceQueryMatchers(v url.Values, required []*labels.Matcher, queryEndpoint bool) error {
	paramValue := v.Get(queryParam)
	if len(paramValue) > maxQueryLength {
		return fmt.Errorf("%w: query too long", ErrInvalidQuery)
	}

	selectorRequired, pipelineRequired := partitionRequiredMatchers(required, queryEndpoint)
	if paramValue == "" {
		if queryEndpoint {
			return fmt.Errorf("%w: empty query", ErrInvalidQuery)
		}
		if len(pipelineRequired) > 0 {
			return fmt.Errorf("%w: label endpoints require indexed stream labels", ErrInvalidQuery)
		}
		if len(selectorRequired) == 0 {
			v.Del(queryParam)
			return nil
		}

		v.Set(queryParam, requiredSelector(selectorRequired))
		return nil
	}

	if queryEndpoint {
		expr, err := logqlv2.ParseExpr(paddedLogQL(paramValue))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidQuery, err)
		}
		selectorsBefore := countSelectorNodes(expr)
		sourceSelectors, err := streamSelectors(paramValue)
		if err != nil || len(sourceSelectors) != len(logQueryStrings(expr)) {
			return fmt.Errorf("%w: query stream selectors could not be located", ErrInvalidQuery)
		}

		// The upstream AST renderer does not escape label-filter values, which
		// can corrupt valid client filters containing quotes or backslashes.
		// Inject the authorization stages textually, then reparse and validate
		// the result so syntax and structure cannot be weakened by the rewrite.
		rewritten, err := injectQueryMatchers(paramValue, selectorRequired, pipelineRequired)
		if err != nil {
			return err
		}
		reparsed, err := logqlv2.ParseExpr(paddedLogQL(rewritten))
		if err != nil {
			return fmt.Errorf("%w: rewritten query does not parse: %w", ErrInvalidQuery, err)
		}
		if countSelectorNodes(reparsed) != selectorsBefore ||
			!allSelectorsCarry(reparsed, selectorRequired) ||
			!querySelectorsCarryLeadingPipeline(rewritten, pipelineRequired) {
			return fmt.Errorf("%w: rewritten query failed selector enforcement", ErrInvalidQuery)
		}
		v.Set(queryParam, rewritten)
		return nil
	}

	if len(pipelineRequired) > 0 {
		return fmt.Errorf("%w: label endpoints require indexed stream labels", ErrInvalidQuery)
	}
	rewritten, err := appendSelectorMatchers(paramValue, selectorRequired)
	if err != nil {
		return err
	}
	v.Set(queryParam, rewritten)
	return nil
}

func logQueryStrings(expr logqlv2.Expr) []string {
	var out []string
	expr.Walk(func(e any) {
		if lq, ok := e.(*logqlv2.LogQueryExpr); ok {
			out = append(out, lq.String())
		}
	})
	return out
}

// paddedLogQL prevents the LogQL lexer's double-hyphen scanning loop from
// running forever when a valid or malformed token ends at EOF.
func paddedLogQL(query string) string {
	return query + " "
}

func countSelectorNodes(expr logqlv2.Expr) int {
	count := 0
	expr.Walk(func(e any) {
		switch e.(type) {
		case *logqlv2.LogQueryExpr, *logqlv2.StreamMatcherExpr:
			count++
		}
	})
	return count
}

func allSelectorsCarry(expr logqlv2.Expr, required []*labels.Matcher) bool {
	ok := true
	expr.Walk(func(e any) {
		var matchers []*labels.Matcher
		switch le := e.(type) {
		case *logqlv2.LogQueryExpr:
			matchers = le.Matchers()
		case *logqlv2.StreamMatcherExpr:
			matchers = le.Matchers()
		default:
			return
		}
		for _, requiredMatcher := range required {
			found := false
			for _, matcher := range matchers {
				if matcher.Name == requiredMatcher.Name &&
					matcher.Type == requiredMatcher.Type &&
					matcher.Value == requiredMatcher.Value {
					found = true
					break
				}
			}
			if !found {
				ok = false
			}
		}
	})
	return ok
}

// partitionRequiredMatchers splits authorization matchers into those that must
// be injected as stream-selector matchers and those that are applied as
// post-parse label filters. Query endpoints can enforce tenant_name as a
// pipeline filter, matching historical records before it is indexed. Label
// endpoints require it as an indexed stream selector.
func partitionRequiredMatchers(required []*labels.Matcher, queryEndpoint bool) ([]*labels.Matcher, []*labels.Matcher) {
	var selector, pipeline []*labels.Matcher
	for _, matcher := range required {
		if matcher.Name == tenantLabel && !queryEndpoint {
			selector = append(selector, matcher)
			continue
		}
		pipeline = append(pipeline, matcher)
	}
	return selector, pipeline
}

// combineLabelMatchers combines the query label matchers with matchers that
// must be enforced as stream selectors. A required matcher replaces any client
// matcher for the same label, so the injected tenant filter cannot be weakened
// or inverted by client-supplied matchers.
func combineLabelMatchers(queryMatchers, requiredMatchers []*labels.Matcher) []*labels.Matcher {
	matchers := make([]*labels.Matcher, 0, len(queryMatchers)+len(requiredMatchers))
	for _, qm := range queryMatchers {
		if !slices.ContainsFunc(requiredMatchers, func(rm *labels.Matcher) bool { return rm.Name == qm.Name }) {
			matchers = append(matchers, qm)
		}
	}
	return append(matchers, requiredMatchers...)
}

func injectQueryMatchers(
	query string,
	selectorRequired,
	pipelineRequired []*labels.Matcher,
) (string, error) {
	if len(selectorRequired) == 0 && len(pipelineRequired) == 0 {
		return query, nil
	}

	selectors, err := streamSelectors(query)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidQuery, err)
	}
	for index := len(selectors) - 1; index >= 0; index-- {
		selector := selectors[index]
		insertionIndex := authorizationInsertionIndex(query, selector.end)
		selectorText := query[selector.start : selector.end+1]
		if len(selectorRequired) > 0 {
			selectorText, err = rewriteStreamSelector(selectorText, selectorRequired)
			if err != nil {
				return "", err
			}
		}
		rewritten := query[:selector.start] + selectorText + query[selector.end+1:insertionIndex]
		if len(pipelineRequired) > 0 {
			rewritten += " | " + pipelineFilter(pipelineRequired)
		}
		query = rewritten + query[insertionIndex:]
	}
	return query, nil
}

func authorizationInsertionIndex(query string, selectorEnd int) int {
	index := selectorEnd + 1
	for index < len(query) {
		switch query[index] {
		case ' ', '\t', '\r', '\n':
			index++
		case '#':
			next, err := skipLineComment(query, index)
			if err != nil {
				return selectorEnd + 1
			}
			index = next
		case '/':
			if index+1 >= len(query) || (query[index+1] != '/' && query[index+1] != '*') {
				return selectorEnd + 1
			}
			next, err := skipComment(query, index)
			if err != nil {
				return selectorEnd + 1
			}
			index = next
		case '[':
			rangeEnd := strings.IndexByte(query[index:], ']')
			if rangeEnd < 0 {
				return selectorEnd + 1
			}
			return index + rangeEnd + 1
		default:
			return selectorEnd + 1
		}
	}
	return selectorEnd + 1
}

func rewriteStreamSelector(selector string, required []*labels.Matcher) (string, error) {
	expr, err := logqlv2.ParseExpr(paddedLogQL(selector))
	if err != nil {
		return "", fmt.Errorf("%w: stream selector does not parse: %w", ErrInvalidQuery, err)
	}

	var matchers []*labels.Matcher
	expr.Walk(func(e any) {
		if logQuery, ok := e.(*logqlv2.LogQueryExpr); ok {
			matchers = logQuery.Matchers()
		}
	})
	return requiredSelector(combineLabelMatchers(matchers, required)), nil
}

func pipelineFilter(matchers []*labels.Matcher) string {
	filters := make([]string, 0, len(matchers))
	for _, matcher := range matchers {
		filters = append(filters, fmt.Sprintf("%s %s %q", matcher.Name, matcher.Type.String(), matcher.Value))
	}
	return strings.Join(filters, " and ")
}

func querySelectorsCarryLeadingPipeline(query string, required []*labels.Matcher) bool {
	if len(required) == 0 {
		return true
	}

	selectors, err := streamSelectors(query)
	if err != nil {
		return false
	}
	expectedPrefix := " | " + pipelineFilter(required)
	for _, selector := range selectors {
		insertionIndex := authorizationInsertionIndex(query, selector.end)
		if !strings.HasPrefix(query[insertionIndex:], expectedPrefix) {
			return false
		}
	}
	return true
}

func appendSelectorMatchers(query string, required []*labels.Matcher) (string, error) {
	selectors, err := streamSelectors(query)
	if err != nil {
		return "", err
	}
	if len(selectors) != 1 {
		return "", fmt.Errorf("%w: label endpoints require exactly one stream selector", ErrInvalidQuery)
	}

	selector := selectors[0]
	if strings.TrimSpace(query[:selector.start]) != "" ||
		strings.TrimSpace(query[selector.end+1:]) != "" {
		return "", fmt.Errorf("%w: label endpoints require a selector-only query", ErrInvalidQuery)
	}
	if len(required) == 0 {
		return query, nil
	}

	matchers := make([]string, 0, len(required))
	for _, matcher := range required {
		matchers = append(matchers, matcher.String())
	}
	if strings.TrimSpace(query[selector.start+1:selector.end]) == "" {
		return query[:selector.start+1] + strings.Join(matchers, ",") + query[selector.end:], nil
	}
	return query[:selector.start+1] + strings.Join(matchers, ",") + "," + query[selector.start+1:], nil
}

func requiredSelector(required []*labels.Matcher) string {
	matchers := make([]string, 0, len(required))
	for _, matcher := range required {
		matchers = append(matchers, matcher.String())
	}
	return "{" + strings.Join(matchers, ",") + "}"
}

type streamSelectorPosition struct {
	start int
	end   int
}

func streamSelectors(query string) ([]streamSelectorPosition, error) {
	var selectors []streamSelectorPosition
	for index := 0; index < len(query); {
		switch query[index] {
		case '"', '\'', '`':
			end, err := quotedStringEnd(query, index)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
			}
			index = end
		case '#':
			next, err := skipLineComment(query, index)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
			}
			index = next
		case '/':
			if index+1 < len(query) && (query[index+1] == '/' || query[index+1] == '*') {
				next, err := skipComment(query, index)
				if err != nil {
					return nil, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
				}
				index = next
				continue
			}
			index++
		case '{':
			selector, err := streamSelectorPositionEnd(query, index)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
			}
			selectors = append(selectors, selector)
			index = selector.end + 1
		default:
			index++
		}
	}
	return selectors, nil
}

func quotedStringEnd(query string, start int) (int, error) {
	quote := query[start]
	for index := start + 1; index < len(query); index++ {
		if quote != '`' && query[index] == '\\' {
			index++
			continue
		}
		if query[index] == quote {
			return index + 1, nil
		}
	}
	return 0, errors.New("unterminated string")
}

func streamSelectorPositionEnd(query string, start int) (streamSelectorPosition, error) {
	for index := start + 1; index < len(query); index++ {
		switch query[index] {
		case '"', '\'', '`':
			end, err := quotedStringEnd(query, index)
			if err != nil {
				return streamSelectorPosition{}, err
			}
			index = end - 1
		case '#':
			next, err := skipLineComment(query, index)
			if err != nil {
				return streamSelectorPosition{}, err
			}
			index = next - 1
		case '/':
			if index+1 >= len(query) || (query[index+1] != '/' && query[index+1] != '*') {
				continue
			}
			next, err := skipComment(query, index)
			if err != nil {
				return streamSelectorPosition{}, err
			}
			index = next - 1
		case '}':
			return streamSelectorPosition{start: start, end: index}, nil
		case '{':
			return streamSelectorPosition{}, errors.New("nested stream selector")
		}
	}
	return streamSelectorPosition{}, errors.New("unterminated stream selector")
}

func skipComment(query string, start int) (int, error) {
	if start+1 < len(query) && query[start+1] == '/' {
		return skipLineComment(query, start)
	}
	if start+1 >= len(query) || query[start+1] != '*' {
		return 0, errors.New("invalid comment")
	}
	end := strings.Index(query[start+2:], "*/")
	if end < 0 {
		return 0, errors.New("unterminated block comment")
	}
	return start + 2 + end + 2, nil
}

func skipLineComment(query string, start int) (int, error) {
	newline := strings.IndexByte(query[start:], '\n')
	if newline < 0 {
		return len(query), nil
	}
	return start + newline + 1, nil
}
