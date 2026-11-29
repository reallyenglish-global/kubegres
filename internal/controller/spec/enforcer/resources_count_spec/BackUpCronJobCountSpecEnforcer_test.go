package resources_count_spec

import (
	"context"
	"errors"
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
		template.ResourcesCreatorFromTemplate{},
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
			container.Env = []core.EnvVar{{Name: "UNRELATED", Value: "keep"}}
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
			if len(env) != 2 || env[1].Name != hostEnv || env[1].Value != tc.wantHost || env[0] != (core.EnvVar{Name: "UNRELATED", Value: "keep"}) || *deleted || updated.UID != before.UID {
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

func TestBackupSourceRetriesWithoutOverwritingConcurrentCronJobChanges(t *testing.T) {
	kubegres, cronJob := newEphemeralBackUpFixture()
	replicas := int32(1)
	kubegres.Spec.Replicas = &replicas
	enforcer, _ := newBackUpEnforcerForTest(t, kubegres, cronJob, nil, errors.New("unexpected CronJob deletion"))
	kubeClient := enforcer.kubegresContext.Client
	key := client.ObjectKeyFromObject(cronJob)
	current := &batch.CronJob{}
	if err := kubeClient.Get(context.Background(), key, current); err != nil {
		t.Fatal(err)
	}
	enforcer.resourcesStates.BackUp.DeployedCronJob = current.DeepCopy()
	container := &current.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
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
	if len(env) != 2 || env[0] != (core.EnvVar{Name: "BACKUP_SOURCE_DB_HOST_NAME", Value: "pg"}) || env[1] != (core.EnvVar{Name: "CONCURRENT", Value: "keep"}) {
		t.Fatal("retry did not update the backup source while preserving the concurrent edit")
	}
}
