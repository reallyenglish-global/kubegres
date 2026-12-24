package resources_count_spec

import (
	"context"
	"testing"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"os"
	postgresV1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"strings"
)

func TestCronTaskOwnership(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	exerciseCronTaskOwnership(t, fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&batch.CronJob{}).Build())
}

func TestCronTaskOwnershipAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to local envtest binaries")
	}
	no := false
	server := &envtest.Environment{UseExistingCluster: &no}
	cfg, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Stop(); err != nil {
			t.Error(err)
		}
	})
	c, err := client.NewWithWatch(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	exerciseCronTaskOwnership(t, c)
}

func exerciseCronTaskOwnership(t *testing.T, c client.WithWatch) {
	x := context.Background()
	pg := &postgresV1.Kubegres{ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: "db"}}
	pg.Spec.Env = []core.EnvVar{{Name: "HOST", Value: "old"}, {Name: "DB", Value: "fallback"}}
	pg.Spec.CronTasks = []postgresV1.KubegresCronTask{{Name: "analyse", Image: "postgres:16", Schedule: "15 2 * * *",
		Env:          []core.EnvVar{{Name: "DB", Value: "private-value"}, {Name: "REMOVE", Value: "obsolete"}},
		Script:       &postgresV1.KubegresCronTaskScript{ConfigMapName: "scripts", Key: "run", MountPath: "/run.sh"},
		Volumes:      []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: "data"}}}},
		VolumeMounts: []core.VolumeMount{{Name: "data", MountPath: "/data"}}}}
	writes := 0
	counted := interceptor.NewClient(c, interceptor.Funcs{
		Update: func(x context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			writes++
			return c.Update(x, o, opts...)
		},
		Patch: func(x context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			writes++
			return c.Patch(x, o, p, opts...)
		}})
	r := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: x, Kubegres: pg, Client: counted})
	reconcile := func() {
		t.Helper()
		if err := r.EnforceSpec(); err != nil {
			t.Fatal(err)
		}
	}
	get := func() *batch.CronJob {
		t.Helper()
		j := &batch.CronJob{}
		if err := c.Get(x, client.ObjectKey{Name: "database-task-analyse", Namespace: "default"}, j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	reconcile()
	j := get()
	if j.Annotations == nil {
		j.Annotations = map[string]string{}
	}
	for _, v := range j.Annotations {
		if strings.Contains(v, "private-value") {
			t.Fatal("env value leaked to metadata")
		}
	}
	j.Annotations["other"] = "keep"
	pod := &j.Spec.JobTemplate.Spec.Template.Spec
	pod.Containers[0].Env = append(pod.Containers[0].Env, core.EnvVar{Name: "OTHER", Value: "keep"})
	pod.Containers = append(pod.Containers, core.Container{Name: "sidecar", Image: "busybox:1", VolumeMounts: []core.VolumeMount{{Name: "data", MountPath: "/shared"}}})
	if err := c.Update(x, j); err != nil {
		t.Fatal(err)
	}
	j = get()
	j.Status.Active = []core.ObjectReference{{Name: "running"}}
	if err := c.Status().Update(x, j); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if writes != 0 {
		t.Fatal("stable task caused write")
	}
	task := &pg.Spec.CronTasks[0]
	task.VolumeMounts[0].ReadOnly = true
	task.VolumeMounts[0].SubPath = "part"
	reconcile()
	reconcile()
	m := get().Spec.JobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts[0]
	if !m.ReadOnly || m.SubPath != "part" || writes != 1 {
		t.Error("owned mount options not updated")
	}
	writes = 0
	task.Script.MountPath = "/new.sh"
	task.Script.ConfigMapName = "new-scripts"
	reconcile()
	reconcile()
	pod = &get().Spec.JobTemplate.Spec.Template.Spec
	if writes != 1 || len(pod.Containers[0].VolumeMounts) != 2 || pod.Containers[0].VolumeMounts[1].MountPath != "/new.sh" || pod.Volumes[1].ConfigMap.Name != "new-scripts" {
		t.Fatal("script relocation and rotation failed")
	}
	writes = 0
	task.Schedule = "0 3 * * *"
	pg.Spec.Env[0].Value = "new"
	task.Env = []core.EnvVar{{Name: "TOKEN", ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{LocalObjectReference: core.LocalObjectReference{Name: "token"}, Key: "key"}}}}
	task.Script = nil
	task.VolumeMounts = nil
	task.Volumes = nil
	reconcile()
	reconcile()
	j = get()
	pod = &j.Spec.JobTemplate.Spec.Template.Spec
	if writes != 1 || j.Spec.Schedule != task.Schedule || j.Annotations["other"] != "keep" || len(j.Status.Active) != 1 {
		t.Fatalf("expected one convergent write preserving metadata and status; writes=%d", writes)
	}
	env := pod.Containers[0].Env
	if len(env) != 4 || env[0].Value != "new" || env[1].Value != "fallback" || env[2].Name != "TOKEN" || env[2].ValueFrom == nil || env[3].Name != "OTHER" {
		t.Error("stale or missing environment")
	}
	if len(pod.Containers[0].VolumeMounts) != 0 || len(pod.Volumes) != 1 || pod.Volumes[0].Name != "data" || len(pod.Containers) != 2 || len(pod.Containers[1].VolumeMounts) != 1 {
		t.Error("obsolete mounts or script retained, or shared data lost")
	}
	task.Env[0].ValueFrom.SecretKeyRef.Name = "rotated"
	reconcile()
	reconcile()
	env = get().Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
	if writes != 2 || len(env) != 4 || env[2].ValueFrom == nil || env[2].ValueFrom.SecretKeyRef == nil || env[2].ValueFrom.SecretKeyRef.Name != "rotated" {
		t.Fatal("Secret rotation did not converge in one write")
	}
	task.Env = nil
	pg.Spec.Env = nil
	reconcile()
	reconcile()
	env = get().Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
	if writes != 3 || len(env) != 1 || env[0].Name != "OTHER" {
		t.Fatal("removing managed env did not preserve injected entry")
	}
}
