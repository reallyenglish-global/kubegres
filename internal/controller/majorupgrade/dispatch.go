package majorupgrade

import (
	"context"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

func submitJob(c rest.Interface) func(context.Context, *batchv1.Job) error {
	return func(ctx context.Context, job *batchv1.Job) error {
		// client-go otherwise retries some POSTs (for example, HTTP 503 with
		// Retry-After). Only this dispatch uses the no-retry request path.
		return c.Post().Namespace(job.Namespace).Resource("jobs").MaxRetries(0).
			VersionedParams(&metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict}, scheme.ParameterCodec).
			Body(job).Do(ctx).Into(job)
	}
}
