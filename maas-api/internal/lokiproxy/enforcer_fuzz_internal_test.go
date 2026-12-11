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
	f.Add(
		`{app="api"} | tenant_name = "tenant-a" and organization_id = "1234" and user_id = "user-abc"`,
		"tenant-a",
		"1234",
		"user-abc",
	)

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
		reparsed, parseErr := logqlv2.ParseExpr(paddedLogQL(rewritten))
		require.NoError(t, parseErr, "rewritten query: %s", rewritten)
		require.Equal(
			t,
			len(logQueryStrings(reparsed)),
			countLeadingInjectedPipelineMatchers(rewritten, required),
			"rewritten query does not carry one authorization chain per log query: %s",
			rewritten,
		)

		labelRequired := []*labels.Matcher{required[0]}
		labelValues := url.Values{queryParam: []string{query}}
		if enforceQueryMatchers(labelValues, labelRequired, false) == nil {
			labelRewritten := labelValues.Get(queryParam)
			labelReparsed, parseErr := logqlv2.ParseExpr(paddedLogQL(labelRewritten))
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

func countLeadingInjectedPipelineMatchers(query string, required []*labels.Matcher) int {
	selectors, err := streamSelectors(query)
	if err != nil {
		return 0
	}

	expectedPrefix := " | " + pipelineFilter(required)
	count := 0
	for _, selector := range selectors {
		insertionIndex := authorizationInsertionIndex(query, selector.end)
		if strings.HasPrefix(query[insertionIndex:], expectedPrefix) {
			count++
		}
	}
	return count
}
