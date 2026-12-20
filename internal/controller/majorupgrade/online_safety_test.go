package majorupgrade

import (
	"context"
	"fmt"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	kubegresv1 "reactive-tech.io/kubegres/api/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"testing"
)

func TestOnlineCredentialMountIsExplicitAndReadableNonRoot(t *testing.T) {
	r, key := onlineFixture(t)
	p := getPlan(t, r, key)
	p.Spec.Preflight.CredentialsSecret = "reviewed-credentials"
	if err := r.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, key)
	pod := onlyJob(t, r).Spec.Template.Spec
	if len(pod.Volumes) != 1 || pod.Volumes[0].Secret.SecretName != "reviewed-credentials" || len(pod.Containers[0].EnvFrom) != 0 || *pod.AutomountServiceAccountToken {
		t.Fatalf("implicit credentials or RBAC: %+v", pod)
	}
	if pod.SecurityContext.FSGroup == nil || *pod.SecurityContext.FSGroup != 65532 {
		t.Fatal("nonroot hook cannot read explicit secret group")
	}
}

func TestOnlineExclusionAndConsentAreRetained(t *testing.T) {
	for _, side := range []string{"app", "green"} {
		t.Run(side, func(t *testing.T) {
			r, key := onlineFixture(t)
			var c kubegresv1.Kubegres
			ck := client.ObjectKey{Namespace: key.Namespace, Name: side}
			if err := r.Get(context.Background(), ck, &c); err != nil {
				t.Fatal(err)
			}
			c.Annotations[onlineLockAnnotation] = "another-plan/another-run"
			if err := r.Update(context.Background(), &c); err != nil {
				t.Fatal(err)
			}
			reconcile(t, r, key)
			if len(jobs(t, r)) != 0 || getPlan(t, r, key).Status.Phase != kubegresv1.MajorUpgradeAborted {
				t.Fatal("competing plan dispatched")
			}
			if err := r.Get(context.Background(), ck, &c); err != nil {
				t.Fatal(err)
			}
			if c.Annotations[onlineLockAnnotation] != "another-plan/another-run" {
				t.Fatal("foreign lock stolen")
			}
		})
	}
}

func TestOnlineUnacknowledgedCreateNeverReissues(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprint(accepted), func(t *testing.T) {
			r, key := onlineFixture(t)
			calls := 0
			original := r.createJob
			r.createJob = func(ctx context.Context, j *batchv1.Job) error {
				calls++
				if accepted {
					if err := original(ctx, j); err != nil {
						return err
					}
				}
				return fmt.Errorf("lost acknowledgement")
			}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err == nil {
				t.Fatal("expected ambiguous create")
			}
			for i := 0; i < 3; i++ {
				reconcile(t, r, key)
			}
			if calls != 1 {
				t.Fatal("ambiguous Create retried")
			}
			if !accepted && getPlan(t, r, key).Status.Phase != kubegresv1.MajorUpgradeAborted {
				t.Fatal("missing evidence accepted")
			}
		})
	}
}

func TestOnlineFailedOrReplacedJobStops(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint(replace), func(t *testing.T) {
			r, key := onlineFixture(t)
			reconcile(t, r, key)
			j := onlyJob(t, r)
			if replace {
				if err := r.Delete(context.Background(), &j); err != nil {
					t.Fatal(err)
				}
				j.ResourceVersion = ""
				j.UID = "replacement"
				if err := r.Create(context.Background(), &j); err != nil {
					t.Fatal(err)
				}
			} else {
				j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				if err := r.Status().Update(context.Background(), &j); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 3; i++ {
				reconcile(t, r, key)
			}
			if getPlan(t, r, key).Status.Phase != kubegresv1.MajorUpgradeAborted || len(jobs(t, r)) != 1 {
				t.Fatal("failed or replaced Job advanced")
			}
		})
	}
}
