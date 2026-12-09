package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// roundTripperFunc adapts a function to http.RoundTripper. It stands in for
// the API-server transport so the auth filter's context handling can be
// exercised without a real (or fake, which cannot hang) API server.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// hangingKubeClient returns a client whose API-server round trips hang until
// the request context is cancelled, recording the deadlines it observed.
// The recorded context must carry the metricsAuthTimeout deadline: without
// context.WithTimeout in metricsAuthFilter the call would block on the
// scraper's context indefinitely.
func hangingKubeClient(t *testing.T) (kubernetes.Interface, *[]time.Time) {
	t.Helper()
	deadlines := &[]time.Time{}

	client, err := kubernetes.NewForConfig(&rest.Config{
		Host: "https://127.0.0.1:1",
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			dl, ok := r.Context().Deadline()
			require.True(t, ok, "TokenReview/SAR requests must carry a deadline")
			*deadlines = append(*deadlines, dl)
			// Simulate a hung API server: the only way this returns is the
			// request context being cancelled by the auth filter's timeout.
			<-r.Context().Done()
			return nil, r.Context().Err()
		}),
	})
	require.NoError(t, err)
	return client, deadlines
}

// TestMetricsAuthFilter_AuthzCallsAreBounded is the regression test for the
// TokenReview/SubjectAccessReview timeout: a hung API server must produce a
// fail-closed 500 within the (injected, shortened) bound instead of holding
// the connection open. Removing the context.WithTimeout in
// metricsAuthFilter makes this test fail on timeout.
func TestMetricsAuthFilter_AuthzCallsAreBounded(t *testing.T) {
	orig := metricsAuthTimeout
	metricsAuthTimeout = 100 * time.Millisecond
	t.Cleanup(func() { metricsAuthTimeout = orig })

	kubeClient, deadlines := hangingKubeClient(t)

	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	filter := metricsAuthFilter(nil, kubeClient, next)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scraper-token")
	w := httptest.NewRecorder()

	done := make(chan int, 1)
	go func() {
		filter.ServeHTTP(w, req)
		done <- w.Code
	}()

	select {
	case code := <-done:
		assert.Equal(t, http.StatusInternalServerError, code, "a hung API server must fail closed")
	case <-time.After(3 * time.Second):
		t.Fatal("auth call was not bounded by metricsAuthTimeout; the request hung")
	}

	require.NotEmpty(t, *deadlines, "a TokenReview must have been attempted")
	for _, dl := range *deadlines {
		assert.WithinDuration(t, time.Now().Add(-metricsAuthTimeout), dl, time.Second,
			"the deadline must be metricsAuthTimeout away from the request start")
	}
}
