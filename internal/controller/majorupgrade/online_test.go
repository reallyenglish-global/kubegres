package majorupgrade

import (
	"context"
	"fmt"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"os"
	"os/exec"
	kubegresv1 "reactive-tech.io/kubegres/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"strings"
	"testing"
	"time"
)

func onlineFixture(t *testing.T) (*Reconciler, client.ObjectKey) {
	r, key := fixture(t, func(p *kubegresv1.MajorUpgrade) {
		p.Spec.Strategy = kubegresv1.MajorUpgradeLogicalReplication
		p.Annotations["kubegres.reactive-tech.io/approve-online-copy"] = "plan-uid/1"
		p.Spec.Bootstrap = p.Spec.Preflight
		p.Spec.Copy = p.Spec.Preflight
		p.Spec.Validate = p.Spec.Preflight
	}, interceptor.Funcs{})
	for _, name := range []string{"app", "green"} {
		var c kubegresv1.Kubegres
		if err := r.Get(context.Background(), client.ObjectKey{Namespace: key.Namespace, Name: name}, &c); err != nil {
			t.Fatal(err)
		}
		c.Annotations = map[string]string{OnlineConsentAnnotation: "plan-uid/1"}
		if err := r.Update(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
	}
	return r, key
}

func approveFreeze(t *testing.T, r *Reconciler, key client.ObjectKey) {
	p := getPlan(t, r, key)
	run := p.Status.OnlineRun
	p.Annotations["kubegres.reactive-tech.io/approve-online-freeze"] = run.ID + "/" + run.Digest
	if err := r.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func TestOnlineCopyDispatchesOrderedDurableJobsAndNeverRoutes(t *testing.T) {
	r, key := onlineFixture(t)
	for _, step := range []string{"preflight", "bootstrap", "copy", "validate"} {
		if step == "validate" {
			approveFreeze(t, r, key)
		}
		reconcile(t, r, key)
		var current *batchv1.Job
		for _, j := range jobs(t, r) {
			if j.Spec.Template.Spec.Containers[0].Name == step {
				current = j.DeepCopy()
			}
		}
		if current == nil {
			t.Fatalf("online workflow did not dispatch %s", step)
		}
		// A restart while the Job is running must observe, not replay.
		reconcile(t, r, key)
		current.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		if err := r.Status().Update(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		reconcile(t, r, key)
	}
	for i := 0; i < 3; i++ {
		reconcile(t, r, key)
	}
	p := getPlan(t, r, key)
	if p.Status.Phase != kubegresv1.MajorUpgradeCutoverReady || len(jobs(t, r)) != 4 {
		t.Fatalf("want copy-only checkpoint and four Jobs: %+v", p.Status)
	}
}

func TestOnlineFreezeRequiresRunBoundApproval(t *testing.T) {
	r, key := onlineFixture(t)
	for i := 0; i < 3; i++ {
		reconcile(t, r, key)
		list := jobs(t, r)
		for _, j := range list {
			if !jobCondition(&j, batchv1.JobComplete) {
				j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
				if err := r.Status().Update(context.Background(), &j); err != nil {
					t.Fatal(err)
				}
			}
		}
		reconcile(t, r, key)
	}
	reconcile(t, r, key)
	if len(jobs(t, r)) != 3 {
		t.Fatal("validate dispatched without freeze approval")
	}
}

func TestOnlineCopyRejectsStorageDrift(t *testing.T) {
	r, key := onlineFixture(t)
	reconcile(t, r, key)
	var c kubegresv1.Kubegres
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: key.Namespace, Name: "app"}, &c); err != nil {
		t.Fatal(err)
	}
	c.Spec.Database.VolumeMount = "/changed"
	if err := r.Update(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, key)
	if getPlan(t, r, key).Status.Phase != kubegresv1.MajorUpgradeAborted {
		t.Fatal("storage drift did not stop workflow")
	}
}

func TestOnlineCopyMissingJobNeverRetries(t *testing.T) {
	r, key := onlineFixture(t)
	reconcile(t, r, key)
	j := onlyJob(t, r)
	if err := r.Delete(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		reconcile(t, r, key)
	}
	if getPlan(t, r, key).Status.Phase != kubegresv1.MajorUpgradeAborted || len(jobs(t, r)) != 0 {
		t.Fatal("ambiguous mutation retried")
	}
}

func TestOnlineCopyRevokedApprovalStopsBeforeNextJob(t *testing.T) {
	r, key := onlineFixture(t)
	reconcile(t, r, key)
	p := getPlan(t, r, key)
	delete(p.Annotations, "kubegres.reactive-tech.io/approve-online-copy")
	if err := r.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, key)
	if getPlan(t, r, key).Status.Phase != kubegresv1.MajorUpgradeAborted {
		t.Fatal("approval revocation did not stop online workflow")
	}
}

// TestOnlineRealMigration executes the controller-emitted hook commands on real,
// disposable PG17/18 servers. The Kubernetes API is an in-process fake: this is
// not a Kind scheduler/Job lifecycle test. No Job succeeds without command exit 0.
func TestOnlineRealMigration(t *testing.T) {
	target := os.Getenv("KUBEGRES_LOGICAL_TARGET")
	if target == "" {
		t.Skip("run make test-major-upgrade-logical-replication")
	}
	r, key := onlineFixture(t)
	p := getPlan(t, r, key)
	for _, h := range []*kubegresv1.MajorUpgradeHook{&p.Spec.Preflight, &p.Spec.Bootstrap, &p.Spec.Copy, &p.Spec.Validate} {
		h.Command = []string{"bash", "/logical-copy.sh"}
	}
	p.Spec.Preflight.Args = []string{"preflight"}
	p.Spec.Bootstrap.Args = []string{"bootstrap"}
	p.Spec.Copy.Args = []string{"copy"}
	p.Spec.Validate.Args = []string{"validate"}
	if err := r.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	executed := map[string]bool{}
	for iteration := 0; iteration < 20; iteration++ {
		p = getPlan(t, r, key)
		if p.Status.OnlineRun != nil && p.Status.OnlineRun.Step == 3 {
			approveFreeze(t, r, key)
		}
		reconcile(t, r, key)
		p = getPlan(t, r, key)
		if p.Status.Phase == kubegresv1.MajorUpgradeCutoverReady {
			if len(executed) != 4 {
				t.Fatal("missing real execution")
			}
			return
		}
		for _, j := range jobs(t, r) {
			if executed[j.Name] {
				continue
			}
			c := j.Spec.Template.Spec.Containers[0]
			dockerRun := func(extra ...string) []byte {
				t.Helper()
				a := []string{"--host", "unix:///var/run/docker.sock", "exec"}
				for _, e := range c.Env {
					a = append(a, "-e", e.Name+"="+e.Value)
				}
				a = append(a, target)
				a = append(a, extra...)
				cmd := exec.Command("docker", a...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("fixture control: %v: %s", err, out)
				}
				return out
			}
			if c.Name == "copy" {
				dockerRun("bash", "-c", "printf '%s %s\\n' \"$KUBEGRES_RUN_ID\" \"$KUBEGRES_PLAN_DIGEST\" > /run-binding")
				out, err := exec.Command("docker", "--host", "unix:///var/run/docker.sock", "exec", "-d", target, "bash", "/fixture.sh", "begin-copy").CombinedOutput()
				if err != nil {
					t.Fatalf("writer start: %v: %s", err, out)
				}
				dockerRun("bash", "-c", "for i in {1..100}; do test ! -f /copy-lock-ready || exit 0; sleep .1; done; exit 1")
			}
			if c.Name == "validate" {
				dockerRun("bash", "-c", "test -f /concurrent-write-proven || { echo 'post-snapshot writes not proven'; exit 1; }")
				dockerRun("bash", "/fixture.sh", "lag")
				if os.Getenv("KUBEGRES_LOGICAL_FAULT") == "data" {
					dockerRun("bash", "-c", "PGSERVICEFILE=/credentials/pg_service.conf psql -XqAt -v ON_ERROR_STOP=1 service=target -c \"UPDATE items SET payload='corrupted' WHERE id=1\"")
				}
				if os.Getenv("KUBEGRES_LOGICAL_FAULT") == "barrier" {
					out, e := exec.Command("docker", "--host", "unix:///var/run/docker.sock", "exec", "-d", target, "bash", "/fixture.sh", "block-barrier").CombinedOutput()
					if e != nil {
						t.Fatalf("barrier fault: %v: %s", e, out)
					}
					dockerRun("bash", "-c", "for i in {1..100}; do test ! -f /barrier-lock-ready || exit 0; sleep .1; done; exit 1")
				}
			}
			args := []string{"--host", "unix:///var/run/docker.sock", "exec"}
			for _, e := range c.Env {
				args = append(args, "-e", e.Name+"="+e.Value)
			}
			args = append(args, target)
			args = append(args, c.Command...)
			args = append(args, c.Args...)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			cmd := exec.CommandContext(ctx, "docker", args...)
			// Disposable fixture settings are supplied separately, never real credentials.
			cmd.Env = os.Environ()
			out, err := cmd.CombinedOutput()
			cancel()
			if err != nil {
				expectedFault := (os.Getenv("KUBEGRES_LOGICAL_FAULT") == "barrier" && strings.Contains(string(out), "final frozen barrier not applied")) || (os.Getenv("KUBEGRES_LOGICAL_FAULT") == "data" && strings.Contains(string(out), "frozen table contents differ"))
				if c.Name == "validate" && expectedFault {
					j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
					if e := r.Status().Update(context.Background(), &j); e != nil {
						t.Fatal(e)
					}
					for n := 0; n < 3; n++ {
						reconcile(t, r, key)
					}
					if getPlan(t, r, key).Status.Phase != kubegresv1.MajorUpgradeAborted || len(jobs(t, r)) != 4 {
						t.Fatal("missing barrier advanced or retried")
					}
					t.Logf("verified controller stops on real %s validation failure without retry or rollback", os.Getenv("KUBEGRES_LOGICAL_FAULT"))
					return
				}
				t.Fatalf("real %s hook: %v: %s", c.Name, err, out)
			}
			t.Logf("executed %s: %s", c.Name, strings.TrimSpace(string(out)))
			executed[j.Name] = true
			j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			if err := r.Status().Update(context.Background(), &j); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Fatal(fmt.Sprintf("migration never reached copy checkpoint: %+v", getPlan(t, r, key).Status))
}
