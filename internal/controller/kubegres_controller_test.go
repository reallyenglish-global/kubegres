package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubegresv1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/maintenance"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newReconcilerForGetTest(t *testing.T, getErr error) *KubegresReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kubegresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	builder := fake.NewClientBuilder().WithScheme(scheme)
	if getErr != nil {
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return getErr
			},
		})
	}
	return &KubegresReconciler{Client: builder.Build(), Logger: logr.Discard(), Scheme: scheme}
}

func TestReconcileReturnsTransientGetError(t *testing.T) {
	wantErr := errors.New("api server unavailable")
	r := newReconcilerForGetTest(t, wantErr)

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "db"}})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Reconcile() error = %v, want %v so the request is retried", err, wantErr)
	}
}

func TestReconcileIgnoresMissingKubegres(t *testing.T) {
	r := newReconcilerForGetTest(t, nil)

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "db"}})
	if err != nil {
		t.Fatalf("Reconcile() error = %v, want nil for a deleted Kubegres", err)
	}
	if result != (ctrl.Result{}) {
		t.Fatalf("Reconcile() result = %+v, want empty result", result)
	}
}

func TestMaintenanceHoldsBeforeEnforcement(t *testing.T) {
	r := newReconcilerForGetTest(t, nil)
	ctx := context.Background()
	db := &kubegresv1.Kubegres{ObjectMeta: meta.ObjectMeta{Name: "db", Namespace: "ns", UID: "cluster"}}
	op := &kubegresv1.MaintenanceOperation{ObjectMeta: meta.ObjectMeta{Name: "op", Namespace: "ns", UID: "operation"}, Spec: kubegresv1.MaintenanceOperationSpec{ExpiresAt: meta.NewTime(time.Now().Add(time.Hour))}, Status: kubegresv1.MaintenanceOperationStatus{OperationID: "operation:cluster:1", Phase: kubegresv1.MaintenancePhaseManualIntervention}}
	for _, obj := range []client.Object{db, op} {
		if err := r.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	r.Maintenance = &maintenance.Observer{Reader: r.Client, Namespace: "ns"}
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(db)})
	if err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("maintenance did not defer enforcement: %+v %v", result, err)
	}
}
