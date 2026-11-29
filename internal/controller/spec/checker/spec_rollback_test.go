package checker

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	postgresv1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"reactive-tech.io/kubegres/internal/controller/ctx/log"
	"reactive-tech.io/kubegres/internal/controller/states"
	"reactive-tech.io/kubegres/internal/controller/states/statefulset"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestSpecRollbackWriteFailureCanBeRetried(t *testing.T) {
	unavailable := errors.New("temporary write failure")
	for _, mode := range []string{"transient", "concurrent edit"} {
		t.Run(mode, func(t *testing.T) {
			request := context.Background()
			storageClass := "local"
			pg := &postgresv1.Kubegres{ObjectMeta: metav1.ObjectMeta{Name: "pg", Namespace: "default"}}
			pg.Spec.Database.StorageClassName = &storageClass
			pg.Spec.Database.Size = "1Gi"
			pg.Spec.Database.VolumeMount = "/bad"
			observed := states.ResourcesStates{}
			observed.StatefulSets.Primary = statefulset.StatefulSetWrapper{
				Pod: statefulset.PodWrapper{IsReady: true},
				StatefulSet: appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{
					Template: core.PodTemplateSpec{Spec: core.PodSpec{Containers: []core.Container{{VolumeMounts: []core.VolumeMount{{MountPath: "/original"}}}}}},
					VolumeClaimTemplates: []core.PersistentVolumeClaim{{Spec: core.PersistentVolumeClaimSpec{
						StorageClassName: &storageClass,
						Resources:        core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}},
					}}},
				}},
			}
			scheme := runtime.NewScheme()
			if err := postgresv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			key := client.ObjectKeyFromObject(pg)
			var writes int
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pg).WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					writes++
					if writes == 1 {
						if mode == "transient" {
							return unavailable
						}
						var edited postgresv1.Kubegres
						if err := c.Get(ctx, key, &edited); err != nil {
							return err
						}
						edited.Spec.Image = "postgres:19"
						if err := c.Update(ctx, &edited); err != nil {
							return err
						}
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			read := func() *postgresv1.Kubegres {
				t.Helper()
				current := &postgresv1.Kubegres{}
				if err := c.Get(request, key, current); err != nil {
					t.Fatal(err)
				}
				return current
			}
			check := func(current *postgresv1.Kubegres) (SpecCheckResult, error) {
				checker := CreateSpecChecker(ctx.KubegresContext{Kubegres: current, Ctx: request, Client: c,
					Log: log.LogWrapper{Kubegres: current, Recorder: record.NewFakeRecorder(10)}}, observed)
				return checker.CheckSpec()
			}
			attempt := read()
			failed, err := check(attempt)
			if (mode == "transient" && !errors.Is(err, unavailable)) || (mode == "concurrent edit" && !apierrors.IsConflict(err)) {
				t.Fatalf("first check must return the %s write failure, got %v", mode, err)
			}
			if failed.FatalErrorMessage != "" {
				t.Fatalf("failed correction reported a completed rollback: %q", failed.FatalErrorMessage)
			}
			if attempt.Spec.Database.VolumeMount != "/bad" || read().Spec.Database.VolumeMount != "/bad" {
				t.Fatal("failed correction must not change observed or stored spec")
			}
			result, err := check(read())
			if err != nil || !result.HasSpecFatalError || result.FatalErrorMessage == "" {
				t.Fatalf("successful rollback should stop this reconcile: result=%+v err=%v", result, err)
			}
			stored := read()
			if stored.Spec.Database.VolumeMount != "/original" || writes != 2 {
				t.Fatalf("rollback did not persist on retry, writes=%d mount=%q", writes, stored.Spec.Database.VolumeMount)
			}
			if mode == "concurrent edit" && stored.Spec.Image != "postgres:19" {
				t.Fatal("retry lost the concurrent user change")
			}
		})
	}
}
