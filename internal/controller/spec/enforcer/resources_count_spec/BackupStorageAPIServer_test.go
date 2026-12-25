package resources_count_spec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	postgresV1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"reactive-tech.io/kubegres/internal/controller/ctx/log"
	"reactive-tech.io/kubegres/internal/controller/spec/template"
	"reactive-tech.io/kubegres/internal/controller/states"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestBackupStorageAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to local envtest binaries")
	}
	no := false
	server := &envtest.Environment{
		UseExistingCluster:    &no,
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Stop(); err != nil {
			t.Error(err)
		}
	})
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := postgresV1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, size, claim string }{
		{"malformed", "1..2Gi", ""},
		{"negative-fallback", "-1Gi", "missing-claim"},
		{"zero", "0", ""},
		{"valid-resize", "2Gi", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := context.Background()
			replicas := int32(1)
			pg := &postgresV1.Kubegres{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: "default"},
				Spec: postgresV1.KubegresSpec{
					Replicas: &replicas,
					Image:    "postgres:18",
					Backup: postgresV1.KubegresBackUp{
						Schedule: "0 * * * *", VolumeMount: "/backup", Size: "1Gi", PvcName: tc.claim,
					},
				},
			}
			if err := c.Create(x, pg); err != nil {
				t.Fatalf("create Kubegres: %v", err)
			}
			reconcile := func(current *batch.CronJob) error {
				kctx := ctx.KubegresContext{Ctx: x, Client: c, Kubegres: pg,
					Log: log.LogWrapper{Kubegres: pg, Recorder: record.NewFakeRecorder(10)}}
				st := states.ResourcesStates{
					BackUp: states.BackUpStates{IsCronJobDeployed: current != nil, DeployedCronJob: current},
					Config: states.ConfigStates{BaseConfigName: "backup-config", ConfigLocations: states.ConfigLocations{BackUpScript: ctx.BaseConfigMapVolumeName}},
				}
				creator := template.CreateResourcesCreatorFromTemplate(kctx, template.CustomConfigSpecHelper{}, template.ResourceTemplateLoader{})
				enforcer := CreateBackUpCronJobCountSpecEnforcer(kctx, st, creator)
				return enforcer.EnforceSpec()
			}
			get := func() (*batch.CronJob, error) {
				current := &batch.CronJob{}
				err := c.Get(x, client.ObjectKey{Namespace: pg.Namespace, Name: ctx.CronJobNamePrefix + pg.Name}, current)
				return current, err
			}
			if err := reconcile(nil); err != nil {
				t.Fatalf("create initial backup CronJob: %v", err)
			}
			original, err := get()
			if err != nil {
				t.Fatal(err)
			}
			pg.Spec.Backup.Size = tc.size
			if err := c.Update(x, pg); err != nil {
				t.Fatalf("expected current Kubegres CRD to admit %q: %v", tc.size, err)
			}
			reconcileErr := reconcile(original)
			current, err := get()
			if tc.name == "valid-resize" {
				if reconcileErr != nil || err != nil {
					t.Fatalf("valid resize: reconcile=%v read=%v", reconcileErr, err)
				}
				storage := current.Spec.JobTemplate.Spec.Template.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate.Spec.Resources.Requests[core.ResourceStorage]
				if storage.Cmp(resource.MustParse(tc.size)) != 0 {
					t.Fatalf("valid resize stored %s, want %s", storage.String(), tc.size)
				}
				return
			}
			if err != nil || current.UID != original.UID || current.ResourceVersion != original.ResourceVersion {
				t.Errorf("invalid size %q must leave the existing backup CronJob unchanged: read=%v reconcile=%v", tc.size, err, reconcileErr)
			}
			if reconcileErr == nil || !strings.Contains(reconcileErr.Error(), "spec.backup.size") {
				t.Errorf("expected a diagnostic for spec.backup.size, got %v", reconcileErr)
			}
		})
	}
}
