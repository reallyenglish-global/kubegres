package maintenance

import (
	"context"
	"errors"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	v1 "reactive-tech.io/kubegres/api/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestObserveMaintenance(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	n := int32(2)
	db := &v1.Kubegres{ObjectMeta: meta.ObjectMeta{Name: "db", Namespace: "ns", UID: "cluster", Generation: 3}, Spec: v1.KubegresSpec{Replicas: &n}}
	op := &v1.MaintenanceOperation{ObjectMeta: meta.ObjectMeta{Name: "work", Namespace: "ns", UID: "op", Generation: 1, Annotations: map[string]string{"kubegres.reactive-tech.io/approve-maintenance": "op:cluster:1"}}, Spec: v1.MaintenanceOperationSpec{KubegresRef: v1.MaintenanceKubegresReference{Name: "db"}, TargetNode: v1.MaintenanceNodeReference{Name: "n1", UID: "node"}, Purpose: v1.NodeUpgrade, ExpiresAt: meta.NewTime(time.Now().Add(time.Hour)), RequesterIdentity: "ops", ApprovalReference: "CHG"}}
	node := &core.Node{ObjectMeta: meta.ObjectMeta{Name: "n1", UID: "node"}, Status: core.NodeStatus{Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(op).WithObjects(db, op, node).Build()
	key := client.ObjectKeyFromObject(op)
	step := func() {
		t.Helper()
		r := &Observer{Client: c, Reader: c, Namespace: "ns"}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, key, op); err != nil {
			t.Fatal(err)
		}
	}
	step()
	if op.Status.Phase != v1.MaintenancePhaseManualIntervention {
		t.Fatalf("missing database pods must pause, got %+v", op.Status)
	}
	step()
	if len(op.Status.History) != 1 {
		t.Fatal("restart replayed pause")
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	n2 := node.DeepCopy()
	n2.ResourceVersion = ""
	n2.Name = "n2"
	n2.UID = "node2"
	must(c.Create(ctx, n2))
	for i, role := range []string{"primary", "replica"} {
		labels := map[string]string{"app": "db", "replicationRole": role}
		sts := &apps.StatefulSet{ObjectMeta: meta.ObjectMeta{Name: role, Namespace: "ns", UID: types.UID(role), Labels: labels, OwnerReferences: []meta.OwnerReference{*meta.NewControllerRef(db, v1.GroupVersion.WithKind("Kubegres"))}}}
		must(c.Create(ctx, sts))
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: role, Namespace: "ns", Labels: labels, OwnerReferences: []meta.OwnerReference{*meta.NewControllerRef(sts, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Spec: core.PodSpec{NodeName: []string{"n1", "n2"}[i]}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
		must(c.Create(ctx, pod))
	}
	step()
	if op.Status.Phase != v1.MaintenancePhaseManualIntervention {
		t.Fatal("automatic resume")
	}
	token := func() string { return op.Status.History[len(op.Status.History)-1].Evidence["resumeToken"] }
	action := func(k, v string) { op.Annotations[k] = v; must(c.Update(ctx, op)); step() }
	action(resume, token())
	if op.Status.Phase != v1.MaintenancePhasePending || op.Status.Conditions[0].Reason != "TopologyObserved" {
		t.Fatalf("resume: %+v", op.Status)
	}
	var pod core.Pod
	must(c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "replica"}, &pod))
	pod.Status.Conditions = append(pod.Status.Conditions, core.PodCondition{Type: core.DisruptionTarget, Status: core.ConditionTrue, Reason: ReasonEvictionByEvictionAPI})
	must(c.Status().Update(ctx, &pod))
	// A second unavailable Pod must not hide the eviction in either list order.
	for _, first := range []string{"primary", "replica"} {
		reader := interceptor.NewClient(c, interceptor.Funcs{List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := base.List(ctx, list, opts...); err != nil {
				return err
			}
			if pods, ok := list.(*core.PodList); ok {
				for i := range pods.Items {
					if pods.Items[i].Name == "primary" {
						pods.Items[i].Status.Conditions = nil
					}
				}
				if pods.Items[0].Name != first {
					pods.Items[0], pods.Items[1] = pods.Items[1], pods.Items[0]
				}
			}
			return nil
		}})
		phase, reason, class, err := (&Observer{Reader: reader}).evaluate(ctx, op.DeepCopy(), time.Now())
		if err != nil || phase != v1.MaintenancePhaseManualIntervention || class != PlannedVoluntaryUnknown {
			t.Errorf("%s first: %s %s %s %v", first, phase, reason, class, err)
		}
		var primaryNode core.Node
		must(c.Get(ctx, client.ObjectKey{Name: "n1"}, &primaryNode))
		primaryNode.Status.Conditions[0].Status = core.ConditionFalse
		must(c.Status().Update(ctx, &primaryNode))
		phase, reason, class, err = (&Observer{Reader: reader}).evaluate(ctx, op.DeepCopy(), time.Now())
		if err != nil || phase != v1.MaintenancePhaseManualIntervention || reason != "UnexpectedDisruption" || class != PlannedVoluntaryUnknown {
			t.Errorf("NotReady node, %s first: %s %s %s %v", first, phase, reason, class, err)
		}
		primaryNode.Status.Conditions[0].Status = core.ConditionTrue
		must(c.Status().Update(ctx, &primaryNode))
	}
	// Race a metadata update with the pause. The eviction is gone by the
	// next read; retrying from scratch would silently lose the stop.
	original := c
	raced := false
	c = interceptor.NewClient(original, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, base client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if !raced && sub == "status" {
			raced = true
			latest := &v1.MaintenanceOperation{}
			must(base.Get(ctx, key, latest))
			latest.Annotations["note"] = "keep"
			must(base.Update(ctx, latest))
			pod.Status.Conditions = pod.Status.Conditions[:1]
			must(base.Status().Update(ctx, &pod))
		}
		return base.SubResource(sub).Update(ctx, obj, opts...)
	}})
	step()
	c = original
	step()
	if !raced || op.Annotations["note"] != "keep" {
		t.Fatal("concurrent metadata update lost")
	}

	if op.Status.Classification != "planned_voluntary_unknown" || op.Status.Phase != v1.MaintenancePhaseManualIntervention {
		t.Fatalf("unrelated eviction: %+v", op.Status)
	}
	pod.Status.Conditions = append(pod.Status.Conditions, core.PodCondition{Type: core.DisruptionTarget, Status: core.ConditionTrue, Reason: ReasonEvictionByEvictionAPI})
	must(c.Status().Update(ctx, &pod))
	old := token()
	action(resume, old)
	if token() == old {
		t.Fatal("unsuccessful resume must consume token")
	}
	held := func(want bool) {
		t.Helper()
		got, err := (&Observer{Reader: c, Namespace: "ns"}).Held(ctx, db)
		must(err)
		if got != want {
			t.Fatalf("hold=%v", got)
		}
	}
	held(true)
	action(abort, "op")
	step()
	held(false)
	if op.Status.Phase != v1.MaintenancePhaseAborted {
		t.Fatal("abort not terminal")
	}
}

func TestObservationBoundaries(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	now := time.Now()
	n := int32(2)
	for _, tc := range []struct {
		name, reason string
		held         bool
	}{
		{"expired", "Expired", false}, {"wrong UID", "ApprovalOrIdentityMismatch", false}, {"missing approval", "AwaitingApproval", false}, {"revoked", "ApprovalOrIdentityMismatch", true}, {"scale", "ScaleDeferred", true}, {"conflict", "ConflictingMaintenance", true}, {"upgrade", "ConflictingUpgrade", true}, {"lost read", "EvidenceUnavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &v1.Kubegres{ObjectMeta: meta.ObjectMeta{Name: "db", Namespace: "ns", UID: "cluster", Generation: 3}, Spec: v1.KubegresSpec{Replicas: &n}}
			op := &v1.MaintenanceOperation{
				ObjectMeta: meta.ObjectMeta{Name: "work", Namespace: "ns", UID: "op", Generation: 1, Annotations: map[string]string{approval: "op:cluster:1"}},
				Spec:       v1.MaintenanceOperationSpec{KubegresRef: v1.MaintenanceKubegresReference{Name: "db"}, TargetNode: v1.MaintenanceNodeReference{UID: "node"}, Purpose: v1.NodeUpgrade, ExpiresAt: meta.NewTime(now.Add(time.Hour)), RequesterIdentity: "ops", ApprovalReference: "CHG"},
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(op)
			switch tc.name {
			case "expired":
				op.Spec.ExpiresAt = meta.NewTime(now.Add(-time.Second))
			case "wrong UID":
				db.UID = "replacement"
			case "missing approval":
				op.Annotations = nil
			case "revoked":
				op.Status.OperationID = identity(op, db)
				op.Annotations = nil
			case "scale":
				op.Status.OperationID = identity(op, db)
				op.Status.DesiredReplicas = 3
			case "conflict":
				other := op.DeepCopy()
				other.Name = "other"
				other.UID = "other"
				other.Annotations[approval] = identity(other, db)
				builder.WithObjects(other)
			case "upgrade":
				builder.WithObjects(&v1.MajorUpgrade{ObjectMeta: meta.ObjectMeta{Name: "upgrade", Namespace: "ns"}, Spec: v1.MajorUpgradeSpec{TargetKubegres: "db"}})
			case "lost read":
				builder.WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*core.PodList); ok {
						return errors.New("unavailable")
					}
					return c.List(ctx, list, opts...)
				}})
			}
			c := builder.WithObjects(db, op).Build()
			r := Observer{Client: c, Reader: c, Namespace: "ns"}
			key := client.ObjectKeyFromObject(op)
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(ctx, key, op); err != nil {
				t.Fatal(err)
			}
			if len(op.Status.Conditions) != 1 || op.Status.Conditions[0].Reason != tc.reason {
				t.Fatalf("status: %+v", op.Status)
			}
			if got, err := r.Held(ctx, db); err != nil || got != tc.held {
				t.Fatalf("held=%t err=%v", got, err)
			}
			if tc.name == "expired" && op.Status.Phase != v1.MaintenancePhaseClosed {
				t.Fatal("not closed")
			}
		})
	}
}
