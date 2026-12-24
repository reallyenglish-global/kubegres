package resources_count_spec

import (
	"context"
	"testing"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	postgresV1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCronTasksEnforcerCreatesUpdatesAndDeletesManagedCronJobs(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	postgres := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: types.UID("database-uid")},
		Spec: postgresV1.KubegresSpec{
			Env: []core.EnvVar{{Name: "INHERITED", Value: "before"}, {Name: "OVERRIDDEN", Value: "old"}},
			CronTasks: []postgresV1.KubegresCronTask{{
				Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16", Command: []string{"sh", "-c"}, Args: []string{"/scripts/analyse.sh"},
				Script:       &postgresV1.KubegresCronTaskScript{ConfigMapName: "maintenance-scripts", Key: "analyse.sh", MountPath: "/scripts/analyse.sh"},
				Env:          []core.EnvVar{{Name: "OVERRIDDEN", Value: "new"}, {Name: "TARGET_DATABASE", Value: "app"}},
				Volumes:      []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}}},
				VolumeMounts: []core.VolumeMount{{Name: "data", MountPath: "/data"}}, ConcurrencyPolicy: "Forbid",
			}},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Client: kubeClient, Kubegres: postgres})
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}

	cronJob := &batch.CronJob{}
	key := client.ObjectKey{Namespace: "default", Name: "database-task-analyse"}
	if err := kubeClient.Get(context.Background(), key, cronJob); err != nil {
		t.Fatal(err)
	}
	if cronJob.Spec.Schedule != "15 2 * * *" || cronJob.Spec.ConcurrencyPolicy != batch.ForbidConcurrent {
		t.Fatalf("unexpected CronJob spec: %#v", cronJob.Spec)
	}
	container := cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	if container.Image != "postgres:16" || len(container.VolumeMounts) != 2 || len(container.Env) != 3 {
		t.Fatalf("task container did not include requested image, mounts, and merged environment: %#v", container)
	}
	if got := container.VolumeMounts[1]; got.Name != "kubegres-task-script" || got.MountPath != "/scripts/analyse.sh" || got.SubPath != "analyse.sh" {
		t.Fatalf("script was not mounted as the requested ConfigMap key: %#v", got)
	}
	if container.Env[0].Name != "INHERITED" || container.Env[1].Value != "new" {
		t.Fatalf("task-local environment did not override inherited environment: %#v", container.Env)
	}

	postgres.Spec.CronTasks[0].Schedule = "30 3 * * *"
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(context.Background(), key, cronJob); err != nil || cronJob.Spec.Schedule != "30 3 * * *" {
		t.Fatalf("CronJob was not updated: %v %#v", err, cronJob.Spec)
	}

	postgres.Spec.CronTasks = nil
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(context.Background(), key, cronJob); err == nil {
		t.Fatal("CronJob was not deleted after task removal")
	}
}

// Proves that spec.cronTasks[].timeZone is wired through to the CronJob's
// spec.timeZone so the task runs in the requested IANA time zone.
func TestCronTasksEnforcerSetsCronJobTimeZone(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	timeZone := "America/New_York"
	postgres := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: types.UID("database-uid")},
		Spec: postgresV1.KubegresSpec{
			CronTasks: []postgresV1.KubegresCronTask{{
				Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16", TimeZone: &timeZone,
			}},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Client: kubeClient, Kubegres: postgres})
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}

	cronJob := &batch.CronJob{}
	key := client.ObjectKey{Namespace: "default", Name: "database-task-analyse"}
	if err := kubeClient.Get(context.Background(), key, cronJob); err != nil {
		t.Fatal(err)
	}
	if cronJob.Spec.TimeZone == nil || *cronJob.Spec.TimeZone != timeZone {
		t.Fatalf("expected CronJob spec.timeZone %q, got %#v", timeZone, cronJob.Spec.TimeZone)
	}

	newZone := "UTC"
	postgres.Spec.CronTasks[0].TimeZone = &newZone
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(context.Background(), key, cronJob); err != nil {
		t.Fatal(err)
	}
	if cronJob.Spec.TimeZone == nil || *cronJob.Spec.TimeZone != newZone {
		t.Fatalf("expected CronJob spec.timeZone to be updated to %q, got %#v", newZone, cronJob.Spec.TimeZone)
	}
}

// Proves that EnforceSpec lists CronJobs with a label selector scoped to the
// reconciling Kubegres, instead of listing every CronJob in the namespace and
// filtering client-side. This keeps reconciles cheap in namespaces with many
// unrelated CronJobs.
func TestCronTasksEnforcerListsCronJobsScopedByLabel(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	postgres := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default", UID: types.UID("alpha-uid")},
	}
	var capturedOpts []client.ListOption
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			capturedOpts = opts
			return c.List(ctx, list, opts...)
		},
	}).Build()
	enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Client: kubeClient, Kubegres: postgres})

	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}

	listOpts := &client.ListOptions{}
	for _, o := range capturedOpts {
		o.ApplyToList(listOpts)
	}
	if listOpts.LabelSelector == nil || listOpts.LabelSelector.Empty() {
		t.Fatal("expected the CronJob listing to carry a non-empty label selector")
	}
	if !listOpts.LabelSelector.Matches(labels.Set{cronTaskOwnerLabel: "alpha"}) {
		t.Fatalf("expected the CronJob listing to be scoped to kubegres %q via label %q, got selector %v", "alpha", cronTaskOwnerLabel, listOpts.LabelSelector)
	}
}

// Proves that EnforceSpec scopes its CronJob listing to the reconciling
// Kubegres, so enforcing one Kubegres's cron tasks never deletes another
// Kubegres's cron task CronJob, while still deleting its own orphan.
func TestCronTasksEnforcerScopesListingToOwningKubegres(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	alpha := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default", UID: types.UID("alpha-uid")},
		Spec: postgresV1.KubegresSpec{
			CronTasks: []postgresV1.KubegresCronTask{{Name: "job", Schedule: "0 0 * * *", Image: "postgres:16"}},
		},
	}
	beta := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "beta", Namespace: "default", UID: types.UID("beta-uid")},
		Spec: postgresV1.KubegresSpec{
			CronTasks: []postgresV1.KubegresCronTask{{Name: "job", Schedule: "0 0 * * *", Image: "postgres:16"}},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	alphaEnforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Client: kubeClient, Kubegres: alpha})
	betaEnforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Client: kubeClient, Kubegres: beta})
	if err := alphaEnforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if err := betaEnforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}

	alphaKey := client.ObjectKey{Namespace: "default", Name: "alpha-task-job"}
	betaKey := client.ObjectKey{Namespace: "default", Name: "beta-task-job"}
	if err := kubeClient.Get(context.Background(), betaKey, &batch.CronJob{}); err != nil {
		t.Fatalf("expected beta's CronJob to exist before alpha is reconciled: %v", err)
	}

	// Remove alpha's task and re-enforce alpha only: alpha's own orphaned
	// CronJob must be deleted, and beta's CronJob must be untouched.
	alpha.Spec.CronTasks = nil
	if err := alphaEnforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}

	if err := kubeClient.Get(context.Background(), alphaKey, &batch.CronJob{}); err == nil {
		t.Fatal("expected alpha's orphaned CronJob to be deleted")
	}
	if err := kubeClient.Get(context.Background(), betaKey, &batch.CronJob{}); err != nil {
		t.Fatalf("expected beta's CronJob to remain untouched by alpha's reconcile: %v", err)
	}
}

func TestCronTasksEnforcerSkipsStableDefaultedCronJobWrites(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	postgres := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: types.UID("database-uid")},
		Spec: postgresV1.KubegresSpec{CronTasks: []postgresV1.KubegresCronTask{{
			Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16",
		}}},
	}
	enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Kubegres: postgres})
	seed := enforcer.newCronJob(postgres.Spec.CronTasks[0])
	seed.ResourceVersion = "7"
	seed.Labels["unrelated-label"] = "keep"
	seed.Annotations = map[string]string{"unrelated-annotation": "keep"}
	seed.Status.Active = []core.ObjectReference{{Name: "active-job"}}
	seed.Spec.ConcurrencyPolicy = batch.AllowConcurrent
	seed.Spec.JobTemplate.Spec.Template.Spec.DNSPolicy = core.DNSClusterFirst
	updates := 0
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(seed).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			updates++
			return c.Patch(ctx, obj, p, opts...)
		},
	}).Build()
	enforcer.kubegresContext.Client = kubeClient
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if updates != 0 {
		t.Fatalf("expected no update for stable defaulted CronJob, got %d", updates)
	}
	got := &batch.CronJob{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(seed), got); err != nil {
		t.Fatal(err)
	}
	if got.Labels["unrelated-label"] != "keep" || got.Annotations["unrelated-annotation"] != "keep" || len(got.Status.Active) != 1 || got.Status.Active[0].Name != "active-job" {
		t.Fatalf("unrelated metadata or status was not preserved: %#v", got)
	}
}

func TestCronTasksEnforcerUpdatesOwnedDriftOnceAndPreservesUnownedFields(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	postgres := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: types.UID("database-uid")},
		Spec: postgresV1.KubegresSpec{CronTasks: []postgresV1.KubegresCronTask{{
			Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16",
		}}},
	}
	enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Kubegres: postgres})
	seed := enforcer.newCronJob(postgres.Spec.CronTasks[0])
	seed.Spec.Schedule = "0 0 * * *"
	seed.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image = "old-image"
	seed.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Command = []string{"stale-command"}
	seed.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args = []string{"stale-arg"}
	seed.Spec.JobTemplate.Spec.Template.Spec.Containers = append(seed.Spec.JobTemplate.Spec.Template.Spec.Containers, core.Container{Name: "sidecar", Image: "keep"})
	seed.Spec.JobTemplate.Spec.Template.Spec.DNSPolicy = core.DNSClusterFirst
	seed.Labels["unrelated-label"] = "keep"
	seed.Annotations = map[string]string{"legacy": "keep"}
	updates := 0
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(seed).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			updates++
			return c.Patch(ctx, obj, p, opts...)
		},
	}).Build()
	enforcer.kubegresContext.Client = kubeClient
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if updates != 1 {
		t.Fatalf("expected one update for owned drift, got %d", updates)
	}
	got := &batch.CronJob{}
	key := client.ObjectKeyFromObject(seed)
	if err := kubeClient.Get(context.Background(), key, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Schedule != "15 2 * * *" || got.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image != "postgres:16" || len(got.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Command) != 0 || len(got.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args) != 0 {
		t.Fatalf("owned fields did not converge or obsolete owned command/args remained: %#v", got.Spec)
	}
	if len(got.Spec.JobTemplate.Spec.Template.Spec.Containers) != 2 || got.Spec.JobTemplate.Spec.Template.Spec.Containers[1].Name != "sidecar" || got.Spec.JobTemplate.Spec.Template.Spec.DNSPolicy != core.DNSClusterFirst || got.Labels["unrelated-label"] != "keep" || got.Annotations["legacy"] != "keep" {
		t.Fatalf("unowned fields were not preserved: %#v", got)
	}
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if updates != 1 {
		t.Fatalf("expected no write after convergence, got %d updates", updates)
	}
}

func TestCronTasksEnforcerDoesNotClobberConcurrentUnrelatedData(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	postgres := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: types.UID("database-uid")},
		Spec: postgresV1.KubegresSpec{CronTasks: []postgresV1.KubegresCronTask{{
			Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16",
		}}},
	}
	enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Kubegres: postgres})
	seed := enforcer.newCronJob(postgres.Spec.CronTasks[0])
	seed.Spec.Schedule = "0 0 * * *"
	seed.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image = "old-image"
	conflicted := false
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(seed).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if !conflicted {
				conflicted = true
				concurrent := &batch.CronJob{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(seed), concurrent); err != nil {
					return err
				}
				concurrent.Annotations = map[string]string{"concurrent": "keep"}
				if err := c.Update(ctx, concurrent); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, p, opts...)
		},
	}).Build()
	enforcer.kubegresContext.Client = kubeClient
	if err := enforcer.EnforceSpec(); err == nil {
		t.Fatal("expected optimistic concurrency conflict")
	}
	got := &batch.CronJob{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(seed), got); err != nil {
		t.Fatal(err)
	}
	if got.Annotations["concurrent"] != "keep" || got.Spec.Schedule != "0 0 * * *" {
		t.Fatalf("stale reconcile clobbered concurrent state: annotations=%v schedule=%q", got.Annotations, got.Spec.Schedule)
	}
}

func TestCronTasksEnforcerRestoresOmittedOverridesAndTracksScriptChanges(t *testing.T) {
	for _, tc := range []string{"time-zone", "policy-history", "script"} {
		t.Run(tc, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := batch.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			task := postgresV1.KubegresCronTask{Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16"}
			zone, limit := "America/New_York", int32(7)
			switch tc {
			case "time-zone":
				task.TimeZone = &zone
			case "policy-history":
				task.ConcurrencyPolicy = "Forbid"
				task.SuccessfulJobsHistoryLimit = &limit
				task.FailedJobsHistoryLimit = &limit
			case "script":
				task.Script = &postgresV1.KubegresCronTaskScript{ConfigMapName: "old-scripts", Key: "old.sh", MountPath: "/scripts/run.sh"}
			}
			postgres := &postgresV1.Kubegres{ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: types.UID("database-uid")}, Spec: postgresV1.KubegresSpec{CronTasks: []postgresV1.KubegresCronTask{task}}}
			enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Kubegres: postgres})
			writes := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{Patch: func(cx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
				writes++
				return c.Patch(cx, o, p, opts...)
			}}).Build()
			enforcer.kubegresContext.Client = c
			if err := enforcer.EnforceSpec(); err != nil {
				t.Fatal(err)
			}
			changed := &postgres.Spec.CronTasks[0]
			switch tc {
			case "time-zone":
				changed.TimeZone = nil
			case "policy-history":
				changed.ConcurrencyPolicy = ""
				changed.SuccessfulJobsHistoryLimit = nil
				changed.FailedJobsHistoryLimit = nil
			case "script":
				changed.Script = &postgresV1.KubegresCronTaskScript{ConfigMapName: "new-scripts", Key: "new.sh", MountPath: "/scripts/run.sh"}
			}
			for i := 0; i < 2; i++ {
				if err := enforcer.EnforceSpec(); err != nil {
					t.Fatal(err)
				}
			}
			got := &batch.CronJob{}
			if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "database-task-analyse"}, got); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "time-zone":
				if got.Spec.TimeZone != nil {
					t.Fatalf("removed time zone still in force: %s (writes=%d)", *got.Spec.TimeZone, writes)
				}
			case "policy-history":
				if got.Spec.ConcurrencyPolicy == batch.ForbidConcurrent || got.Spec.SuccessfulJobsHistoryLimit != nil && *got.Spec.SuccessfulJobsHistoryLimit == limit || got.Spec.FailedJobsHistoryLimit != nil && *got.Spec.FailedJobsHistoryLimit == limit {
					t.Fatalf("removed policy/history overrides still in force (writes=%d)", writes)
				}
			case "script":
				pod := got.Spec.JobTemplate.Spec.Template.Spec
				if pod.Volumes[0].ConfigMap.Name != "new-scripts" || pod.Containers[0].VolumeMounts[0].SubPath != "new.sh" {
					t.Fatalf("stale script: %s/%s (writes=%d)", pod.Volumes[0].ConfigMap.Name, pod.Containers[0].VolumeMounts[0].SubPath, writes)
				}
			}
		})
	}
}

func TestCronTasksEnforcerTreatsNilAndEmptyCommandArgsAsEqual(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := postgresV1.KubegresCronTask{Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16", Command: []string{}, Args: []string{}}
	postgres := &postgresV1.Kubegres{ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: types.UID("database-uid")}, Spec: postgresV1.KubegresSpec{CronTasks: []postgresV1.KubegresCronTask{task}}}
	enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: context.Background(), Kubegres: postgres})
	writes := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{Patch: func(cx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
		writes++
		return c.Patch(cx, o, p, opts...)
	}}).Build()
	enforcer.kubegresContext.Client = c
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := enforcer.EnforceSpec(); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 0 {
		t.Fatalf("nil and empty command/args caused %d updates", writes)
	}
}

func TestCronTaskNameIsDeterministicAndBounded(t *testing.T) {
	name := cronTaskName("a-very-long-kubegres-name-that-cannot-fit-with-a-task", "a-very-long-task-name-that-cannot-fit")
	if len(name) > 63 || name != cronTaskName("a-very-long-kubegres-name-that-cannot-fit-with-a-task", "a-very-long-task-name-that-cannot-fit") {
		t.Fatalf("expected bounded deterministic CronJob name, got %q", name)
	}
}
func TestCronTaskMountOwnership(t *testing.T) {
	for _, tc := range []string{"second path", "defaulted ConfigMap", "defaulted token", "different token lifetime", "occupied task source", "occupied script source", "unowned ConfigMap", "sidecar", "init container", "another task path"} {
		t.Run(tc, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := batch.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			task := postgresV1.KubegresCronTask{Name: "analyse", Schedule: "15 2 * * *", Image: "postgres:16"}
			script := postgresV1.KubegresCronTaskScript{ConfigMapName: "old", Key: "run.sh", MountPath: "/scripts/run.sh"}
			volume := core.Volume{Name: "data", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}}
			first := core.VolumeMount{Name: "data", MountPath: "/data"}
			second := core.VolumeMount{Name: "data", MountPath: "/other"}
			switch tc {
			case "second path", "defaulted ConfigMap", "defaulted token", "different token lifetime":
				if tc == "defaulted ConfigMap" {
					volume.VolumeSource = core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: "settings"}}}
				}
				if tc == "defaulted token" || tc == "different token lifetime" {
					volume.VolumeSource = core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{{ServiceAccountToken: &core.ServiceAccountTokenProjection{Path: "token"}}}}}
				}
				task.Volumes = []core.Volume{volume}
				task.VolumeMounts = []core.VolumeMount{first}
			case "sidecar", "init container", "another task path":
				task.Script = &script
			}
			pg := &postgresV1.Kubegres{ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "default", UID: "db"}, Spec: postgresV1.KubegresSpec{CronTasks: []postgresV1.KubegresCronTask{task}}}
			cx := context.Background()
			enforcer := CreateCronTasksCountSpecEnforcer(ctx.KubegresContext{Ctx: cx, Kubegres: pg})
			seed := enforcer.newCronJob(task).DeepCopy()
			pod := &seed.Spec.JobTemplate.Spec.Template.Spec
			wanted := &pg.Spec.CronTasks[0]
			allow := tc == "second path" || tc == "defaulted ConfigMap" || tc == "defaulted token"
			switch tc {
			case "second path", "defaulted ConfigMap", "defaulted token", "different token lifetime":
				if tc == "defaulted ConfigMap" {
					mode := int32(0644)
					pod.Volumes[0].ConfigMap.DefaultMode = &mode
				}
				if tc == "defaulted token" || tc == "different token lifetime" {
					mode, expiry := int32(0644), int64(3600)
					if tc == "different token lifetime" {
						expiry = 7200
					}
					pod.Volumes[0].Projected.DefaultMode = &mode
					pod.Volumes[0].Projected.Sources[0].ServiceAccountToken.ExpirationSeconds = &expiry
				}
				wanted.VolumeMounts = []core.VolumeMount{first, second}
			case "occupied task source":
				pod.Volumes = []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: "other"}}}}
				wanted.Volumes = []core.Volume{volume}
				wanted.VolumeMounts = []core.VolumeMount{first}
			case "occupied script source", "unowned ConfigMap":
				volume.Name = cronTaskScriptVolume
				if tc == "unowned ConfigMap" {
					volume.VolumeSource = core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: "other"}}}
				}
				pod.Volumes = []core.Volume{volume}
				wanted.Script = &script
			default:
				observer := core.Container{Name: "observer", Image: "keep", VolumeMounts: []core.VolumeMount{{Name: cronTaskScriptVolume, MountPath: "/observe"}}}
				switch tc {
				case "sidecar":
					pod.Containers = append(pod.Containers, observer)
				case "init container":
					pod.InitContainers = []core.Container{observer}
				case "another task path":
					pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, observer.VolumeMounts[0])
				}
				changed := script
				changed.ConfigMapName = "new"
				changed.Key = "new.sh"
				wanted.Script = &changed
			}
			writes := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(seed).WithInterceptorFuncs(interceptor.Funcs{Patch: func(x context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
				writes++
				return c.Patch(x, o, p, opts...)
			}}).Build()
			enforcer.kubegresContext.Client = c
			for pass := 1; pass <= 2; pass++ {
				err := enforcer.EnforceSpec()
				if !allow {
					if err == nil || writes != 0 {
						t.Fatalf("expected conflict without writes; err=%v writes=%d", err, writes)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				got := &batch.CronJob{}
				if err := c.Get(cx, client.ObjectKeyFromObject(seed), got); err != nil {
					t.Fatal(err)
				}
				mounts := got.Spec.JobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts
				if writes != 1 || len(mounts) != 2 || mounts[0].MountPath != first.MountPath || mounts[1].MountPath != second.MountPath || mounts[1].Name != second.Name {
					t.Fatalf("pass %d: mounts=%v writes=%d", pass, mounts, writes)
				}
			}
		})
	}
}
