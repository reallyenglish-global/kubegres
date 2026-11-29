package failover

import (
	"context"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	v1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"reactive-tech.io/kubegres/internal/controller/ctx/log"
	"reactive-tech.io/kubegres/internal/controller/ctx/status"
	"reactive-tech.io/kubegres/internal/controller/operation"
	"reactive-tech.io/kubegres/internal/controller/spec/template"
	"reactive-tech.io/kubegres/internal/controller/states"
	"reactive-tech.io/kubegres/internal/controller/states/statefulset"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPromotionPersistsShutdownHook(t *testing.T) {
	for _, mode := range []string{"default", "custom", "no lifecycle"} {
		t.Run(mode, func(t *testing.T) {
			loader := template.ResourceTemplateLoader{}
			replica, err := loader.LoadReplicaStatefulSet()
			if err != nil {
				t.Fatal(err)
			}
			replica.Name, replica.Namespace, replica.ResourceVersion = "pg-2", "default", ""
			container := &replica.Spec.Template.Spec.Containers[0]
			switch mode {
			case "custom":
				container.Lifecycle.PreStop = &core.LifecycleHandler{Exec: &core.ExecAction{Command: []string{"/custom/drain"}}}
			case "no lifecycle":
				container.Lifecycle = nil
			}
			var wantPreStop *core.LifecycleHandler
			if container.Lifecycle != nil {
				wantPreStop = container.Lifecycle.PreStop.DeepCopy()
			}
			if mode == "default" && wantPreStop == nil {
				t.Fatal("replica template must supply the default shutdown hook")
			}
			kubegres := &v1.Kubegres{ObjectMeta: metav1.ObjectMeta{Name: "pg", Namespace: "default"}}
			scheme := runtime.NewScheme()
			if err := appsv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&replica).Build()
			kc := ctx.KubegresContext{Kubegres: kubegres, Ctx: context.Background(), Client: c,
				Log:    log.LogWrapper{Kubegres: kubegres, Recorder: record.NewFakeRecorder(10)},
				Status: &status.KubegresStatusWrapper{Kubegres: kubegres}}
			op := operation.CreateBlockingOperation(kc)
			failover := CreatePrimaryToReplicaFailOver(kc, states.ResourcesStates{}, op)
			op.AddConfig(failover.CreateOperationConfigForFailingOver())
			if err := failover.promoteReplicaToPrimary(statefulset.StatefulSetWrapper{InstanceIndex: 2, StatefulSet: replica}); err != nil {
				t.Fatal(err)
			}

			// Read only the persisted template a restarted controller or a
			// replacement Pod would see, without a corrective reconcile.
			var promoted appsv1.StatefulSet
			if err := c.Get(kc.Ctx, client.ObjectKeyFromObject(&replica), &promoted); err != nil {
				t.Fatal(err)
			}
			got := promoted.Spec.Template.Spec.Containers[0].Lifecycle
			wantPostStart := &core.LifecycleHandler{Exec: &core.ExecAction{Command: []string{"sh", "-c", "/tmp/promote_replica_to_primary.sh"}}}
			if got == nil || !reflect.DeepEqual(got.PostStart, wantPostStart) {
				t.Fatalf("promoted lifecycle missing promotion hook: %#v", got)
			}
			if !reflect.DeepEqual(got.PreStop, wantPreStop) {
				t.Fatalf("persisted PreStop = %#v, want %#v", got.PreStop, wantPreStop)
			}
		})
	}
}
