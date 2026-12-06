package majorupgrade

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	"k8s.io/client-go/rest"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPreflightJobCreateDoesNotRetryAtHTTPBoundary(t *testing.T) {
	attempts := 0
	httpClient := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != "/apis/batch/v1/namespaces/upgrade-ops/jobs" {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		attempts++
		resp := &http.Response{StatusCode: http.StatusServiceUnavailable,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"ServiceUnavailable","code":503}`))}
		if attempts == 1 {
			resp.Header.Set("Retry-After", "0")
		}
		return resp, nil
	})}
	batch, err := batchclient.NewForConfigAndClient(&rest.Config{Host: "https://kube.invalid"}, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "preflight-test", Namespace: testNamespace}}
	if err := submitJob(batch.RESTClient())(context.Background(), job); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("expected service unavailable, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("Job POST was retried: %d attempts", attempts)
	}
}
