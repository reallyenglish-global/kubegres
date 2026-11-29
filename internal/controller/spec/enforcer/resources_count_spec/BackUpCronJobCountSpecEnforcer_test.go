package resources_count_spec

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	postgresV1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"reactive-tech.io/kubegres/internal/controller/ctx/log"
	"reactive-tech.io/kubegres/internal/controller/spec/template"
	states2 "reactive-tech.io/kubegres/internal/controller/states"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// newEphemeralBackUpFixture returns a Kubegres whose backup names a PVC, and
// a CronJob created with an ephemeral volume because that PVC did not exist.
func newEphemeralBackUpFixture() (*postgresV1.Kubegres, *batch.CronJob) {
	kubegres := &postgresV1.Kubegres{
		ObjectMeta: metav1.ObjectMeta{Name: "pg", Namespace: "default", UID: "pg-owner"},
		Spec: postgresV1.KubegresSpec{
			Image: "postgres:18",
			Backup: postgresV1.KubegresBackUp{
				Schedule:    "0 * * * *",
				VolumeMount: "/var/lib/backup",
				PvcName:     "backup-pvc",
			},
		},
	}
	cronJob := &batch.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "backup-pg", Namespace: "default", OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(kubegres, postgresV1.GroupVersion.WithKind(ctx.KindKubegres)),
		}},
		Spec: batch.CronJobSpec{
			Schedule: "0 * * * *",
			JobTemplate: batch.JobTemplateSpec{Spec: batch.JobSpec{Template: core.PodTemplateSpec{Spec: core.PodSpec{
				Containers: []core.Container{{Image: "postgres:18", VolumeMounts: []core.VolumeMount{{MountPath: "/var/lib/backup"}}, Env: []core.EnvVar{{Name: "BACKUP_SOURCE_DB_HOST_NAME", Value: "pg-replica"}}}},
				Volumes: []core.Volume{
					{VolumeSource: core.VolumeSource{Ephemeral: &core.EphemeralVolumeSource{}}},
					{VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: "base-config-pg"}}}},
				},
			}}}},
		},
	}
	return kubegres, cronJob
}

func newBackUpEnforcerForTest(t *testing.T, kubegres *postgresV1.Kubegres, cronJob *batch.CronJob, pvcGetErr error, deleteErr error) (BackUpCronJobCountSpecEnforcer, *bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := batch.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := core.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	deleted := false
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cronJob).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isPvc := obj.(*core.PersistentVolumeClaim); isPvc && pvcGetErr != nil {
					return pvcGetErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleted = true
				if deleteErr != nil {
					return deleteErr
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()

	enforcer := CreateBackUpCronJobCountSpecEnforcer(
		ctx.KubegresContext{
			Kubegres: kubegres,
			Ctx:      context.Background(),
			Client:   kubeClient,
			Log:      log.LogWrapper{Kubegres: kubegres, Recorder: record.NewFakeRecorder(10)},
		},
		states2.ResourcesStates{
			BackUp: states2.BackUpStates{IsCronJobDeployed: true, DeployedCronJob: cronJob},
			Config: states2.ConfigStates{
				BaseConfigName:  "base-config-pg",
				ConfigLocations: states2.ConfigLocations{BackUpScript: ctx.BaseConfigMapVolumeName},
			},
		},
		template.CreateResourcesCreatorFromTemplate(ctx.KubegresContext{Kubegres: kubegres}, template.CustomConfigSpecHelper{}, template.ResourceTemplateLoader{}),
	)
	return enforcer, &deleted
}

func TestBackUpEnforceSpecKeepsEquivalentEphemeralStorageWhenPvcIsMissing(t *testing.T) {
	kubegres, cronJob := newEphemeralBackUpFixture()
	kubegres.Spec.Backup.Size = "1024Mi"
	cronJob.Spec.JobTemplate.Spec.Template.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate = &core.PersistentVolumeClaimTemplate{
		Spec: core.PersistentVolumeClaimSpec{Resources: core.VolumeResourceRequirements{
			Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")},
		}},
	}
	enforcer, deleted := newBackUpEnforcerForTest(t, kubegres, cronJob, nil, errors.New("unexpected CronJob deletion"))

	err := enforcer.EnforceSpec()
	if *deleted {
		t.Fatal("backup CronJob using equivalent ephemeral storage was deleted although the PVC still does not exist")
	}
	if err != nil {
		t.Fatalf("EnforceSpec() error = %v, want nil", err)
	}
}

func TestBackUpEnforceSpecDetectsChangedEphemeralStorageWhenPvcIsMissing(t *testing.T) {
	kubegres, cronJob := newEphemeralBackUpFixture()
	kubegres.Spec.Backup.Size = "2Gi"
	cronJob.Spec.JobTemplate.Spec.Template.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate = &core.PersistentVolumeClaimTemplate{
		Spec: core.PersistentVolumeClaimSpec{Resources: core.VolumeResourceRequirements{
			Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")},
		}},
	}
	enforcer, _ := newBackUpEnforcerForTest(t, kubegres, cronJob, nil, nil)

	hasChanged, err := enforcer.hasSpecChanged()
	if err != nil {
		t.Fatalf("hasSpecChanged() error = %v", err)
	}
	if !hasChanged {
		t.Fatal("backup CronJob with a different ephemeral storage request was not marked changed")
	}
}

func TestBackUpEnforceSpecKeepsCronJobWhenPvcLookupFails(t *testing.T) {
	kubegres, cronJob := newEphemeralBackUpFixture()
	wantErr := errors.New("api server unavailable")
	enforcer, deleted := newBackUpEnforcerForTest(t, kubegres, cronJob, wantErr, nil)

	if err := enforcer.EnforceSpec(); !errors.Is(err, wantErr) {
		t.Fatalf("EnforceSpec() error = %v, want %v", err, wantErr)
	}
	if *deleted {
		t.Fatal("backup CronJob was deleted although the PVC lookup failed")
	}
}

func TestBackupSourceFollowsReplicaCountWithoutReplacingCronJob(t *testing.T) {
	const hostEnv = "BACKUP_SOURCE_DB_HOST_NAME"
	for _, tc := range []struct {
		name, oldHost, wantHost string
		replicas                int32
		customHost, unowned     bool
	}{
		{"scale down", "pg-replica", "pg", 1, false, false},
		{"scale up", "pg", "pg-replica", 2, false, false},
		{"no change", "pg-replica", "pg-replica", 3, false, false},
		{"missing host", "", "pg", 1, false, false},
		{"explicit override", "custom.example", "custom.example", 1, true, false},
		{"unowned CronJob", "pg-replica", "pg-replica", 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kubegres, cronJob := newEphemeralBackUpFixture()
			kubegres.Spec.Replicas = &tc.replicas
			cronJob.UID = "existing-backup-cronjob"
			if tc.unowned {
				cronJob.OwnerReferences = nil
			}
			container := &cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
			// This preceding generated entry anchors even a missing host.
			container.Env = []core.EnvVar{{Name: "BACKUP_DESTINATION_FOLDER", Value: "keep"}}
			if tc.customHost {
				container.Env = append(container.Env, core.EnvVar{Name: hostEnv, Value: "pg"})
			}
			if tc.oldHost != "" {
				container.Env = append(container.Env, core.EnvVar{Name: hostEnv, Value: tc.oldHost})
			}
			if tc.customHost {
				kubegres.Spec.Env = []core.EnvVar{{Name: hostEnv, Value: tc.oldHost}}
			}
			enforcer, deleted := newBackUpEnforcerForTest(t, kubegres, cronJob, nil, errors.New("must not delete a CronJob to change its host"))
			read := func() *batch.CronJob {
				t.Helper()
				current := &batch.CronJob{}
				if err := enforcer.kubegresContext.Client.Get(context.Background(), client.ObjectKeyFromObject(cronJob), current); err != nil {
					t.Fatal(err)
				}
				return current
			}
			before := read()
			enforcer.resourcesStates.BackUp.DeployedCronJob = before
			if err := enforcer.EnforceSpec(); err != nil {
				t.Fatal(err)
			}
			updated := read()
			env := updated.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
			wantLength := 2
			if tc.customHost {
				wantLength++
			}
			if len(env) != wantLength || env[len(env)-1].Name != hostEnv || env[len(env)-1].Value != tc.wantHost || env[0] != (core.EnvVar{Name: "BACKUP_DESTINATION_FOLDER", Value: "keep"}) || *deleted || updated.UID != before.UID {
				t.Fatalf("CronJob must keep its identity and unrelated env and set backup host to %q; got env %+v", tc.wantHost, env)
			}
			if (updated.ResourceVersion != before.ResourceVersion) != (tc.oldHost != tc.wantHost) {
				t.Fatal("unexpected write behavior on first reconcile")
			}
			enforcer.resourcesStates.BackUp.DeployedCronJob = updated
			if err := enforcer.EnforceSpec(); err != nil {
				t.Fatal(err)
			}
			if read().ResourceVersion != updated.ResourceVersion {
				t.Fatal("second reconcile updated a converged CronJob")
			}
		})
	}
}

func TestBackupSourceOwnsOnlyHostEntries(t *testing.T) {
	host := func(value string) core.EnvVar { return core.EnvVar{Name: ctx.EnvVarNameBackupSourceHost, Value: value} }
	tz := core.EnvVar{Name: "TZ", Value: "UTC"}
	tokyo := core.EnvVar{Name: "TZ", Value: "Asia/Tokyo"}
	dup := core.EnvVar{Name: "TZ", Value: "Europe/London"}
	ext := core.EnvVar{Name: "EXT", Value: "untouched"}
	endpoint := core.EnvVar{Name: "DB_ENDPOINT", Value: "pg-alternate"}
	expr := host("$(DB_ENDPOINT)")
	consumer := core.EnvVar{Name: "DSN", Value: "postgres://$(BACKUP_SOURCE_DB_HOST_NAME)"}
	// Start from the rendered single-instance environment, then simulate an
	// injector appending a consumer or a dependency unknown to the creator.
	pg, _ := newEphemeralBackUpFixture()
	single := int32(1)
	pg.Spec.Replicas = &single
	creator := template.CreateResourcesCreatorFromTemplate(ctx.KubegresContext{Kubegres: pg}, template.CustomConfigSpecHelper{}, template.ResourceTemplateLoader{})
	generated, err := creator.DesiredBackupEnv()
	if err != nil {
		t.Fatal(err)
	}
	injected := func(v core.EnvVar) []core.EnvVar { return append(generated[:len(generated):len(generated)], v) }

	for _, tc := range []struct {
		name             string
		replicas         int32
		spec, live, want []core.EnvVar
		conflict         bool
	}{
		{"stable", 2, []core.EnvVar{tz}, []core.EnvVar{host("pg-replica"), tokyo, ext, dup}, []core.EnvVar{host("pg-replica"), tokyo, ext, dup}, false},
		{"scale down", 1, []core.EnvVar{tz}, []core.EnvVar{host("pg-replica"), tokyo, ext, dup}, []core.EnvVar{host("pg"), tokyo, ext, dup}, false},
		{"scale up", 2, []core.EnvVar{tz}, []core.EnvVar{host("pg"), tokyo, ext, dup}, []core.EnvVar{host("pg-replica"), tokyo, ext, dup}, false},
		{"missing unrelated does not get created", 1, []core.EnvVar{tz}, []core.EnvVar{host("pg-replica")}, []core.EnvVar{host("pg")}, false},
		{"insert before subsequent consumer", 1, []core.EnvVar{endpoint, expr, consumer}, []core.EnvVar{host("pg"), endpoint, consumer}, []core.EnvVar{host("pg"), endpoint, expr, consumer}, false},
		{"reuse existing valid gap", 1, []core.EnvVar{endpoint, expr, consumer}, []core.EnvVar{host("pg"), endpoint, ext, host("old"), consumer}, []core.EnvVar{host("pg"), endpoint, ext, expr, consumer}, false},
		{"missing fallback without anchors", 1, nil, []core.EnvVar{ext}, nil, true},
		{"external consumer across new override", 1, []core.EnvVar{host("custom")}, injected(core.EnvVar{Name: "EXT_DSN", Value: "postgres://$(BACKUP_SOURCE_DB_HOST_NAME)"}), nil, true},
		{"external dependency across new override", 1, []core.EnvVar{expr}, injected(endpoint), nil, true},
		{"ambiguous new gap", 1, []core.EnvVar{endpoint, expr, consumer}, []core.EnvVar{host("pg-replica"), endpoint, ext, consumer}, nil, true},
		{"missing nonadjacent expression anchor", 1, []core.EnvVar{endpoint, tz, expr, consumer}, []core.EnvVar{host("pg"), tokyo, host("old"), consumer}, nil, true},
		{"existing gap amid extra same-name entries", 1, []core.EnvVar{tz}, []core.EnvVar{dup, host("pg"), tokyo}, []core.EnvVar{dup, host("pg"), tokyo}, false},
		{"missing expression anchor", 1, []core.EnvVar{endpoint, expr, consumer}, []core.EnvVar{host("pg-replica"), consumer}, nil, true},
		{"contradictory anchors", 1, []core.EnvVar{endpoint, expr, consumer}, []core.EnvVar{host("pg-replica"), consumer, endpoint}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg, cj := newEphemeralBackUpFixture()
			pg.Spec.Env = tc.spec
			pg.Spec.Replicas = &tc.replicas
			cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env = tc.live
			e, _ := newBackUpEnforcerForTest(t, pg, cj, nil, errors.New("unexpected deletion"))
			for pass := 1; pass <= 2; pass++ {
				before := e.resourcesStates.BackUp.DeployedCronJob
				err := e.EnforceSpec()
				if (err != nil) != tc.conflict || (err != nil && !strings.Contains(err.Error(), "host placement conflict")) {
					t.Fatalf("unexpected reconcile result: %v", err)
				}
				after := &batch.CronJob{}
				if err := e.kubegresContext.Client.Get(context.Background(), client.ObjectKeyFromObject(cj), after); err != nil {
					t.Fatal(err)
				}
				want := tc.want
				if tc.conflict {
					want = tc.live
				}
				got := after.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("env = %v, want %v", got, want)
				}
				wantWrite := pass == 1 && !reflect.DeepEqual(tc.live, want)
				if (before.ResourceVersion != after.ResourceVersion) != wantWrite {
					t.Fatal("unexpected write")
				}
				e.resourcesStates.BackUp.DeployedCronJob = after
			}
		})
	}
}

// Compare the serialized environment to creation: kubelet expands $(VAR) in
// declaration order and skips an optional SecretKeyRef when its key is absent.
func TestBackupSourceMatchesFreshTemplate(t *testing.T) {
	const host = ctx.EnvVarNameBackupSourceHost
	endpoint := core.EnvVar{Name: "DB_ENDPOINT", Value: "upstream"}
	expression := core.EnvVar{Name: host, Value: "$(DB_ENDPOINT)"}
	optional := true
	ref := core.EnvVar{Name: host, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{LocalObjectReference: core.LocalObjectReference{Name: "backup"}, Key: "absent", Optional: &optional}}}
	for _, tc := range []struct {
		name     string
		old, new []core.EnvVar
		replicas int32
	}{
		{"add expression after its dependency", []core.EnvVar{endpoint}, []core.EnvVar{endpoint, expression}, 2},
		{"scale down with unchanged optional key", []core.EnvVar{ref}, []core.EnvVar{ref}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg, _ := newEphemeralBackUpFixture()
			replicas := int32(2)
			pg.Spec.Replicas = &replicas
			pg.Spec.Env = tc.old
			pg.Spec.Backup.Size = "1Gi"
			creator := template.CreateResourcesCreatorFromTemplate(ctx.KubegresContext{Kubegres: pg}, template.CustomConfigSpecHelper{}, template.ResourceTemplateLoader{})
			fresh := func() *batch.CronJob {
				t.Helper()
				cj, err := creator.CreateBackUpCronJob("base-config-pg", true)
				if err != nil {
					t.Fatal(err)
				}
				return &cj
			}
			old := fresh()
			old.UID = "existing"
			extra := core.EnvVar{Name: "EXTERNAL", Value: "keep"}
			ctn := &old.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
			ctn.Env = append([]core.EnvVar{extra}, ctn.Env...)
			enforcer, _ := newBackUpEnforcerForTest(t, pg, old, nil, errors.New("unexpected deletion"))
			c := enforcer.kubegresContext.Client
			replicas = tc.replicas
			pg.Spec.Env = tc.new
			want := append([]core.EnvVar{extra}, fresh().Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env...)
			for pass := 1; pass <= 2; pass++ {
				before := enforcer.resourcesStates.BackUp.DeployedCronJob
				if err := enforcer.EnforceSpec(); err != nil {
					t.Fatal(err)
				}
				after := &batch.CronJob{}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(old), after); err != nil {
					t.Fatal(err)
				}
				got := after.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("reconciled env = %v; fresh env with external entry = %v", got, want)
				}
				if after.UID != old.UID || (before.ResourceVersion == after.ResourceVersion) != (pass == 2) {
					t.Fatalf("unexpected identity or write on pass %d", pass)
				}
				enforcer.resourcesStates.BackUp.DeployedCronJob = after
			}
		})
	}
}

func TestBackupSourceOverrideTransitions(t *testing.T) {
	const host = ctx.EnvVarNameBackupSourceHost
	literal := func(value string) core.EnvVar { return core.EnvVar{Name: host, Value: value} }
	secret := func(key string) core.EnvVar {
		return core.EnvVar{Name: host, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{LocalObjectReference: core.LocalObjectReference{Name: "backup"}, Key: key}}}
	}
	kubegres, cronJob := newEphemeralBackUpFixture()
	replicas := int32(1) // The deployed template still points at the replica.
	kubegres.Spec.Replicas = &replicas
	enforcer, _ := newBackUpEnforcerForTest(t, kubegres, cronJob, nil, errors.New("unexpected deletion"))
	c := enforcer.kubegresContext.Client
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Name: "running-backup", Namespace: cronJob.Namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cronJob, batch.SchemeGroupVersion.WithKind("CronJob"))}}, Spec: *cronJob.Spec.JobTemplate.Spec.DeepCopy(), Status: batch.JobStatus{Active: 1}}
	if err := c.Create(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	read := func() *batch.CronJob {
		t.Helper()
		current := &batch.CronJob{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(cronJob), current); err != nil {
			t.Fatal(err)
		}
		return current
	}
	for _, tc := range []struct {
		name      string
		overrides []core.EnvVar
		want      core.EnvVar
	}{
		{"add literal", []core.EnvVar{literal("custom")}, literal("custom")},
		{"change literal, last declaration wins", []core.EnvVar{literal("ignored"), literal("new")}, literal("new")},
		{"literal to reference", []core.EnvVar{secret("host")}, secret("host")},
		{"change reference key", []core.EnvVar{secret("next")}, secret("next")},
		{"remove override", nil, literal("pg")},
	} {
		kubegres.Spec.Env = tc.overrides
		for pass := 1; pass <= 2; pass++ {
			before := read()
			enforcer.resourcesStates.BackUp.DeployedCronJob = before
			if err := enforcer.EnforceSpec(); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			after := read()
			env := after.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
			wantEnv := append([]core.EnvVar{literal("pg")}, tc.overrides...)
			if !reflect.DeepEqual(env, wantEnv) || !reflect.DeepEqual(env[len(env)-1], tc.want) {
				t.Fatalf("%s: got env %+v, want %+v", tc.name, env, tc.want)
			}
			if pass == 2 && after.ResourceVersion != before.ResourceVersion {
				t.Fatalf("%s: wrote converged CronJob", tc.name)
			}
		}
	}
	currentJob := &batch.Job{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(job), currentJob); err != nil {
		t.Fatal(err)
	}
	if currentJob.ResourceVersion != job.ResourceVersion || !reflect.DeepEqual(currentJob.Spec, job.Spec) {
		t.Fatal("running backup Job changed")
	}
}

func TestBackupSourceDefaultedFieldRefIsConverged(t *testing.T) {
	kubegres, cronJob := newEphemeralBackUpFixture()
	host := core.EnvVar{Name: ctx.EnvVarNameBackupSourceHost, ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{FieldPath: "metadata.name"}}}
	kubegres.Spec.Env = []core.EnvVar{host}
	deployed := host.DeepCopy()
	deployed.ValueFrom.FieldRef.APIVersion = "v1" // Defaulted by the Kubernetes API on the CronJob.
	cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env = []core.EnvVar{{Name: host.Name, Value: "pg-replica"}, *deployed}
	enforcer, _ := newBackUpEnforcerForTest(t, kubegres, cronJob, nil, errors.New("unexpected deletion"))
	before := cronJob.ResourceVersion
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	current := &batch.CronJob{}
	if err := enforcer.kubegresContext.Client.Get(context.Background(), client.ObjectKeyFromObject(cronJob), current); err != nil {
		t.Fatal(err)
	}
	if current.ResourceVersion != before {
		t.Fatal("wrote CronJob for an equivalent fieldRef")
	}
}

func TestBackupSourceRetriesWithoutOverwritingConcurrentCronJobChanges(t *testing.T) {
	kubegres, cronJob := newEphemeralBackUpFixture()
	replicas := int32(1)
	kubegres.Spec.Replicas = &replicas
	kubegres.Spec.Env = []core.EnvVar{{Name: "TZ", Value: "UTC"}}
	cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env = append(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env, kubegres.Spec.Env...)
	enforcer, _ := newBackUpEnforcerForTest(t, kubegres, cronJob, nil, errors.New("unexpected CronJob deletion"))
	kubeClient := enforcer.kubegresContext.Client
	key := client.ObjectKeyFromObject(cronJob)
	current := &batch.CronJob{}
	if err := kubeClient.Get(context.Background(), key, current); err != nil {
		t.Fatal(err)
	}
	enforcer.resourcesStates.BackUp.DeployedCronJob = current.DeepCopy()
	container := &current.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	container.Env[1].Value = "Asia/Tokyo"
	container.Env = append(container.Env, core.EnvVar{Name: "CONCURRENT", Value: "keep"})
	if err := kubeClient.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.EnforceSpec(); !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict from a stale CronJob, got %v", err)
	}
	if err := kubeClient.Get(context.Background(), key, current); err != nil {
		t.Fatal(err)
	}
	enforcer.resourcesStates.BackUp.DeployedCronJob = current
	if err := enforcer.EnforceSpec(); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(context.Background(), key, current); err != nil {
		t.Fatal(err)
	}
	env := current.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
	if len(env) != 3 || env[0] != (core.EnvVar{Name: "BACKUP_SOURCE_DB_HOST_NAME", Value: "pg"}) || env[1] != (core.EnvVar{Name: "TZ", Value: "Asia/Tokyo"}) || env[2] != (core.EnvVar{Name: "CONCURRENT", Value: "keep"}) {
		t.Fatal("retry did not update the backup source while preserving the concurrent edit")
	}
}
