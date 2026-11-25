package lokiproxy

import (
	"net/url"
	"strings"
	"testing"

	logqlv2 "github.com/observatorium/api/logql/v2"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func FuzzEnforceQueryMatchers(f *testing.F) {
	f.Add(`{app="api"}`, "tenant-a", "1234", "user-abc")
	f.Add(`{app="api"} | json | level="info"`, "tenant-a", "1234", "user-abc")
	f.Add(`sum(count_over_time({app="api"}[5m]))`, "tenant-a", "1234", "user-abc")
	f.Add(
		`{app="api"} | line_format `+"`"+`{{ if eq .level \"info\" }}{{ .message }}{{ end }}`+"`",
		"tenant-a",
		"1234",
		"user-abc",
	)
	f.Add(
		`sum by (line) (sum_over_time({service_name="models-as-a-service"} `+
			`| label_format line="{{__line__}}" [1h])) or count by (tenant_name, line) `+
			`(count_over_time({service_name=~".+"} | label_format line="{{__line__}}" [1h])) #@`+"`"+` [1h]))`,
		"tenant-a",
		"1234",
		"user-abc",
	)
	f.Add(`{app="api"}`, `tenant-" or user_id!="user-abc`, `org-" or user_id!="user-abc`, `user-" or tenant_name!="tenant-a`)

	f.Fuzz(func(t *testing.T, query, tenant, organization, user string) {
		required := []*labels.Matcher{
			{Type: labels.MatchEqual, Name: tenantLabel, Value: tenant},
			{Type: labels.MatchEqual, Name: organizationLabel, Value: organization},
			{Type: labels.MatchEqual, Name: userLabel, Value: user},
		}

		values := url.Values{queryParam: []string{query}}
		err := enforceQueryMatchers(values, required, true)
		if err != nil {
			return
		}

		rewritten := values.Get(queryParam)
		reparsed, parseErr := logqlv2.ParseExpr(rewritten)
		require.NoError(t, parseErr, "rewritten query: %s", rewritten)
		require.Equal(
			t,
			len(logQueryStrings(reparsed)),
			countInjectedPipelineMatchers(rewritten, required),
			"rewritten query does not carry one authorization chain per log query: %s",
			rewritten,
		)

		labelRequired := []*labels.Matcher{required[0]}
		labelValues := url.Values{queryParam: []string{query}}
		if enforceQueryMatchers(labelValues, labelRequired, false) == nil {
			labelRewritten := labelValues.Get(queryParam)
			labelReparsed, parseErr := logqlv2.ParseExpr(labelRewritten)
			require.NoError(t, parseErr, "rewritten label query: %s", labelRewritten)
			require.True(
				t,
				allSelectorsCarry(labelReparsed, labelRequired),
				"rewritten label query does not carry the tenant matcher: %s",
				labelRewritten,
			)
		}
	})
}

type logQLToken struct {
	text     string
	isString bool
}

func countInjectedPipelineMatchers(query string, required []*labels.Matcher) int {
	tokens := logQLTokens(query)
	count := 0
	for index, token := range tokens {
		if token.isString || token.text != "|" {
			continue
		}

		position := index + 1
		valid := true
		for matcherIndex, matcher := range required {
			if position+2 >= len(tokens) ||
				tokens[position].isString || tokens[position].text != matcher.Name ||
				tokens[position+1].isString || tokens[position+1].text != matcher.Type.String() ||
				!tokens[position+2].isString || tokens[position+2].text != matcher.Value {
				valid = false
				break
			}
			position += 3
			if matcherIndex+1 < len(required) {
				if position >= len(tokens) || tokens[position].isString || tokens[position].text != "and" {
					valid = false
					break
				}
				position++
			}
		}
		if valid {
			count++
		}
	}
	return count
}

func logQLTokens(query string) []logQLToken {
	var tokens []logQLToken
	var current strings.Builder

	flush := func() {
		if current.Len() > 0 {
			tokens = append(tokens, logQLToken{text: current.String()})
			current.Reset()
		}
	}

	for index := 0; index < len(query); index++ {
		if query[index] == ' ' || query[index] == '\t' || query[index] == '\n' || query[index] == '\r' {
			flush()
			continue
		}
		if query[index] != '"' && query[index] != '\'' && query[index] != '`' {
			current.WriteByte(query[index])
			continue
		}

		flush()
		value, next, valid := decodeLogQLString(query, index)
		if !valid {
			return nil
		}
		tokens = append(tokens, logQLToken{text: value, isString: true})
		index = next
	}
	flush()
	return tokens
}

func decodeLogQLString(query string, start int) (string, int, bool) {
	quote := query[start]
	var value strings.Builder
	for index := start + 1; index < len(query); index++ {
		if quote != '`' && query[index] == '\\' {
			if index+1 >= len(query) {
				return "", 0, false
			}
			index++
			switch query[index] {
			case 'n':
				value.WriteByte('\n')
			case 'r':
				value.WriteByte('\r')
			case 't':
				value.WriteByte('\t')
			case '"', '\'', '\\':
				value.WriteByte(query[index])
			default:
				value.WriteByte('\\')
				value.WriteByte(query[index])
			}
			continue
		}
		if query[index] == quote {
			return value.String(), index, true
		}
		value.WriteByte(query[index])
	}
	return "", 0, false
}
