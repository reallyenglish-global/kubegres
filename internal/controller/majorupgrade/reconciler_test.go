package majorupgrade

import (
	"context"
	"fmt"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kubegresv1 "reactive-tech.io/kubegres/api/v1"
)

const testNamespace = "upgrade-ops"

func fixture(t *testing.T, edit func(*kubegresv1.MajorUpgrade), intercept interceptor.Funcs) (*Reconciler, client.ObjectKey) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{kubegresv1.AddToScheme, batchv1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	plan := &kubegresv1.MajorUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade", Namespace: testNamespace, UID: "plan-uid", Generation: 1,
			Annotations: map[string]string{"kubegres.reactive-tech.io/approve-preflight": "plan-uid/1"}},
		Spec: validSpec(),
	}
	plan.Spec.SourceUID, plan.Spec.TargetKubegres, plan.Spec.TargetUID = "app-uid", "green", "green-uid"
	plan.Spec.Preflight.Image = "example.test/tools@sha256:" + strings.Repeat("a", 64)
	if edit != nil {
		edit(plan)
	}
	cluster := func(name, image string) *kubegresv1.Kubegres {
		c := &kubegresv1.Kubegres{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: types.UID(name + "-uid")}}
		c.Spec.Image = image
		return c
	}
	create := intercept.Create
	intercept.Create = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		job, ok := obj.(*batchv1.Job)
		if !ok {
			t.Fatalf("unexpected create: %T", obj)
		}
		if job.UID == "" {
			job.UID = "job-uid" // the fake client does not assign an API-server UID
		}
		if create != nil {
			return create(ctx, c, obj, opts...)
		}
		return c.Create(ctx, obj, opts...)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(plan, &batchv1.Job{}).
		WithObjects(plan, cluster("app", "postgres:15"), cluster("green", "postgres:16")).WithInterceptorFuncs(intercept).Build()
	return &Reconciler{Client: c, Reader: c, Namespace: testNamespace,
		createJob: func(ctx context.Context, job *batchv1.Job) error { return c.Create(ctx, job) }}, client.ObjectKeyFromObject(plan)
}

func reconcile(t *testing.T, r *Reconciler, key client.ObjectKey) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func getPlan(t *testing.T, r *Reconciler, key client.ObjectKey) *kubegresv1.MajorUpgrade {
	t.Helper()
	var plan kubegresv1.MajorUpgrade
	if err := r.Get(context.Background(), key, &plan); err != nil {
		t.Fatal(err)
	}
	return &plan
}

func jobs(t *testing.T, r *Reconciler) []batchv1.Job {
	t.Helper()
	var list batchv1.JobList
	if err := r.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func onlyJob(t *testing.T, r *Reconciler) batchv1.Job {
	t.Helper()
	list := jobs(t, r)
	if len(list) != 1 {
		t.Fatalf("want one Job, got %d", len(list))
	}
	return list[0]
}

func assertCondition(t *testing.T, r *Reconciler, key client.ObjectKey, reason string) {
	t.Helper()
	plan := getPlan(t, r, key)
	cond := meta.FindStatusCondition(plan.Status.Conditions, "Preflight")
	if cond == nil || cond.Reason != reason || cond.ObservedGeneration != plan.Generation || plan.Status.ObservedGeneration != plan.Generation {
		t.Fatalf("want %s at generation %d; got %+v", reason, plan.Generation, plan.Status)
	}
}

func TestPreflightDispatchRequiresApprovalAndDurableClaim(t *testing.T) {
	ctx := context.Background()
	r, key := fixture(t, nil, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		var plan kubegresv1.MajorUpgrade
		if err := c.Get(ctx, keyForTest(), &plan); err != nil {
			t.Fatal(err)
		}
		cond := meta.FindStatusCondition(plan.Status.Conditions, "Preflight")
		if cond == nil || cond.Reason != "DispatchClaimed" {
			t.Fatalf("create preceded durable claim: %+v", plan.Status)
		}
		return c.Create(ctx, obj, opts...)
	}})
	r.Namespace = ""
	reconcile(t, r, key)
	if len(jobs(t, r)) != 0 || len(getPlan(t, r, key).Status.Conditions) != 0 {
		t.Fatal("disabled runner mutated state")
	}
	r.Namespace = "other-namespace"
	reconcile(t, r, key)
	if len(jobs(t, r)) != 0 || len(getPlan(t, r, key).Status.Conditions) != 0 {
		t.Fatal("runner touched an untrusted namespace")
	}
	r.Namespace = testNamespace
	reconcile(t, r, key)
	list := jobs(t, r)
	if len(list) != 1 {
		t.Fatalf("approved preflight created %d Jobs, want one", len(list))
	}
	j := list[0]
	pod := j.Spec.Template.Spec
	if j.Namespace != key.Namespace || len(j.OwnerReferences) != 1 || j.OwnerReferences[0].UID != "plan-uid" ||
		pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken || pod.ServiceAccountName != "kubegres-major-upgrade-preflight" ||
		pod.RestartPolicy != corev1.RestartPolicyNever || j.Spec.PodReplacementPolicy == nil || *j.Spec.PodReplacementPolicy != batchv1.Failed ||
		len(pod.Volumes) != 0 || len(pod.Containers) != 1 || len(pod.Containers[0].Env) != 0 || len(pod.Containers[0].EnvFrom) != 0 ||
		j.Spec.BackoffLimit == nil || *j.Spec.BackoffLimit != 0 || j.Spec.ActiveDeadlineSeconds == nil || *j.Spec.ActiveDeadlineSeconds != 300 || j.Spec.TTLSecondsAfterFinished != nil {
		t.Fatalf("unexpected preflight isolation/retry settings: %+v", j.Spec)
	}
	assertCondition(t, r, key, "JobRunning")
	if err := r.Delete(ctx, &j); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, key)
	reconcile(t, r, key)
	assertCondition(t, r, key, "JobMissing")
	if len(jobs(t, r)) != 0 {
		t.Fatal("missing Job was replayed")
	}
}

func keyForTest() client.ObjectKey {
	return client.ObjectKey{Namespace: testNamespace, Name: "upgrade"}
}

func TestPreflightLeavesLegacyPlanUntouched(t *testing.T) {
	r, key := fixture(t, func(p *kubegresv1.MajorUpgrade) {
		p.Annotations = nil
		p.Spec.SourceUID, p.Spec.TargetUID, p.Spec.TargetKubegres = "", "", ""
	}, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			t.Fatal("legacy plan status was changed")
			return nil
		},
	})
	reconcile(t, r, key)
	if len(jobs(t, r)) != 0 {
		t.Fatal("legacy plan created a Job")
	}
}

func TestPreflightBlocksStaleAndInvalidPlans(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		edit         func(*kubegresv1.MajorUpgrade)
	}{
		{"wrong plan UID", "ApprovalRequired", func(p *kubegresv1.MajorUpgrade) { p.UID = "different" }},
		{"stale generation", "ApprovalRequired", func(p *kubegresv1.MajorUpgrade) { p.Generation++ }},
		{"wrong source UID", "IdentityMismatch", func(p *kubegresv1.MajorUpgrade) { p.Spec.SourceUID = "wrong" }},
		{"wrong target image", "IdentityMismatch", func(p *kubegresv1.MajorUpgrade) { p.Spec.TargetImage = "postgres:17" }},
		{"downgrade", "InvalidPlan", func(p *kubegresv1.MajorUpgrade) { p.Spec.TargetImage = "postgres:14" }},
		{"floating preflight", "InvalidPlan", func(p *kubegresv1.MajorUpgrade) { p.Spec.Preflight.Image = "example.test/tools:latest" }},
		{"same cluster", "InvalidPlan", func(p *kubegresv1.MajorUpgrade) { p.Spec.TargetKubegres = p.Spec.SourceKubegres }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, key := fixture(t, tc.edit, interceptor.Funcs{})
			reconcile(t, r, key)
			if len(jobs(t, r)) != 0 {
				t.Fatal("blocked plan created a Job")
			}
			assertCondition(t, r, key, tc.reason)
		})
	}
}

func TestPreflightStopsAtTerminalJobOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		conditions   []batchv1.JobCondition
	}{
		{"completed", "JobCompleted", []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
		{"failed", "JobFailed", []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}},
		{"contradictory", "JobAmbiguous", []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}, {Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, key := fixture(t, nil, interceptor.Funcs{})
			reconcile(t, r, key)
			j := onlyJob(t, r)
			j.Status.Conditions = tc.conditions
			if err := r.Status().Update(ctx, &j); err != nil {
				t.Fatal(err)
			}
			if result := reconcile(t, r, key); !result.IsZero() {
				t.Fatalf("terminal result requeued: %+v", result)
			}
			reconcile(t, r, key)
			assertCondition(t, r, key, tc.reason)
			if got := jobs(t, r); len(got) != 1 || got[0].UID != j.UID {
				t.Fatalf("another phase ran: %+v", got)
			}
			p := getPlan(t, r, key)
			if p.Status.Phase == kubegresv1.MajorUpgradeCutoverReady || p.Status.Phase == kubegresv1.MajorUpgradeCompleted {
				t.Fatalf("preflight promoted the migration: %+v", p.Status)
			}
		})
	}
}

func TestPreflightRecoversCreateWhenStatusWriteFails(t *testing.T) {
	ctx := context.Background()
	calls := 0
	r, key := fixture(t, nil, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		calls++
		if calls == 2 {
			return fmt.Errorf("injected post-create status failure")
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}})
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
		t.Fatal("expected post-create status failure")
	}
	assertCondition(t, r, key, "DispatchClaimed")
	if len(jobs(t, r)) != 1 {
		t.Fatal("Job was not created before status failure")
	}
	reconcile(t, r, key)
	assertCondition(t, r, key, "JobRunning")
	if len(jobs(t, r)) != 1 {
		t.Fatal("Job was replayed")
	}
}

func TestPreflightNeverReplaysLostOrAmbiguousCreate(t *testing.T) {
	for _, createJob := range []bool{false, true} {
		t.Run(fmt.Sprintf("created=%t", createJob), func(t *testing.T) {
			ctx := context.Background()
			attempts := 0
			r, key := fixture(t, nil, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				attempts++
				if createJob {
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
				}
				return apierrors.NewTimeoutError("outcome not known", 0)
			}})
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
				t.Fatal("expected ambiguous create response")
			}
			if createJob {
				j := onlyJob(t, r)
				if err := r.Delete(ctx, &j); err != nil {
					t.Fatal(err)
				}
			}
			reconcile(t, r, key)
			reconcile(t, r, key)
			assertCondition(t, r, key, "JobMissing")
			if attempts != 1 || len(jobs(t, r)) != 0 {
				t.Fatalf("dispatch retried: %d attempts", attempts)
			}
		})
	}
}

func TestPreflightRejectsForeignOrReplacedJob(t *testing.T) {
	for _, replaceUID := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaceUID=%t", replaceUID), func(t *testing.T) {
			ctx := context.Background()
			r, key := fixture(t, nil, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if existing := c.Get(ctx, client.ObjectKeyFromObject(obj), &batchv1.Job{}); existing == nil {
					return fmt.Errorf("unexpected duplicate create")
				}
				return c.Create(ctx, obj, opts...)
			}})
			reconcile(t, r, key)
			j := onlyJob(t, r)
			if replaceUID {
				if err := r.Delete(ctx, &j); err != nil {
					t.Fatal(err)
				}
				copy := j.DeepCopy()
				copy.ResourceVersion = ""
				copy.UID = "replacement"
				if err := r.Create(ctx, copy); err != nil {
					t.Fatal(err)
				}
			} else {
				j.OwnerReferences[0].UID = "foreign"
				if err := r.Update(ctx, &j); err != nil {
					t.Fatal(err)
				}
			}
			reconcile(t, r, key)
			assertCondition(t, r, key, "JobMismatch")
			if len(jobs(t, r)) != 1 {
				t.Fatal("foreign Job was changed or removed")
			}
		})
	}
}

func TestPreflightSpecEditAfterDispatchDoesNotReplay(t *testing.T) {
	ctx := context.Background()
	r, key := fixture(t, nil, interceptor.Funcs{})
	reconcile(t, r, key)
	p := getPlan(t, r, key)
	p.Generation++ // fake client does not implement generation updates
	p.Annotations["kubegres.reactive-tech.io/approve-preflight"] = "plan-uid/2"
	p.Spec.Preflight.Args = []string{"changed"}
	if err := r.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, key)
	assertCondition(t, r, key, "PlanChanged")
	list := jobs(t, r)
	if len(list) != 1 || len(list[0].Spec.Template.Spec.Containers[0].Args) != 0 {
		t.Fatal("edited plan changed or replayed the launched Job")
	}
}
func TestPreflightLostClaimResponseDoesNotDispatch(t *testing.T) {
	ctx := context.Background()
	attempts := 0
	r, key := fixture(t, nil, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := c.SubResource(sub).Update(ctx, obj, opts...); err != nil {
				return err
			}
			attempts++
			if attempts == 1 {
				return apierrors.NewTimeoutError("claim response lost", 0)
			}
			return nil
		},
	})
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
		t.Fatal("expected a lost claim response")
	}
	assertCondition(t, r, key, "DispatchClaimed")
	reconcile(t, r, key)
	assertCondition(t, r, key, "JobMissing")
	if len(jobs(t, r)) != 0 {
		t.Fatal("an unacknowledged claim authorized dispatch")
	}
}

func TestPreflightRevocationBetweenClaimAndCreate(t *testing.T) {
	r, key := fixture(t, nil, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := c.SubResource(sub).Update(ctx, obj, opts...); err != nil {
				return err
			}
			if p := obj.(*kubegresv1.MajorUpgrade); p.Annotations != nil {
				copy := p.DeepCopy()
				copy.Annotations = nil
				return c.Update(ctx, copy)
			}
			return nil
		},
	})
	reconcile(t, r, key)
	assertCondition(t, r, key, "ApprovalRevoked")
	if len(jobs(t, r)) != 0 {
		t.Fatal("revoked approval authorized dispatch")
	}
}

func TestPreflightRejectsJobFromDifferentDispatch(t *testing.T) {
	ctx := context.Background()
	r, key := fixture(t, nil, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			foreign := obj.DeepCopyObject().(*batchv1.Job)
			foreign.Annotations["kubegres.reactive-tech.io/preflight-dispatch"] = "different-dispatch"
			if err := c.Create(ctx, foreign, opts...); err != nil {
				return err
			}
			return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), obj.GetName())
		},
	})
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
		t.Fatal("expected create collision")
	}
	reconcile(t, r, key)
	assertCondition(t, r, key, "JobMismatch")
	reconcile(t, r, key)
	j := onlyJob(t, r)
	if j.Annotations["kubegres.reactive-tech.io/preflight-dispatch"] != "different-dispatch" {
		t.Fatal("existing Job was changed")
	}
}
