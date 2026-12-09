package majorupgrade

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kubegresv1 "reactive-tech.io/kubegres/api/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const OnlineApprovalAnnotation = "kubegres.reactive-tech.io/approve-online-copy"
const OnlineConsentAnnotation = "kubegres.reactive-tech.io/online-copy-consent"
const onlineLockAnnotation = "kubegres.reactive-tech.io/online-copy-lock"

var onlineSteps = []string{"preflight", "bootstrap", "copy", "validate"}

func planDigest(p *kubegresv1.MajorUpgrade) string {
	b, _ := json.Marshal(p.Spec)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func clusterDigest(c *kubegresv1.Kubegres) string {
	b, _ := json.Marshal(c.Spec)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func onlineHooks(p *kubegresv1.MajorUpgrade) []kubegresv1.MajorUpgradeHook {
	return []kubegresv1.MajorUpgradeHook{p.Spec.Preflight, p.Spec.Bootstrap, p.Spec.Copy, p.Spec.Validate}
}
func onlineJobName(p *kubegresv1.MajorUpgrade) string {
	h := sha256.Sum256([]byte(p.UID))
	return fmt.Sprintf("pgmajor-online-%x-%d", h[:16], p.Status.OnlineRun.Step)
}
func onlineApproved(p *kubegresv1.MajorUpgrade) bool {
	return p.UID != "" && p.Generation > 0 && p.Annotations[OnlineApprovalAnnotation] == fmt.Sprintf("%s/%d", p.UID, p.Generation)
}

// onlineIdentity obtains two resourceVersion-guarded, persistent object locks.
// They have no owner/TTL and are deliberately never released automatically,
// including on CR deletion. Removing them requires an external recovery review.
func (r *Reconciler) onlineIdentity(ctx context.Context, p *kubegresv1.MajorUpgrade, acquire bool) (string, error) {
	if problem, err := r.identityProblem(ctx, p); problem != "" || err != nil {
		return problem, err
	}
	consent := fmt.Sprintf("%s/%d", p.UID, p.Generation)
	lock := string(p.UID) + "/" + p.Status.OnlineRun.ID
	for _, name := range []string{p.Spec.SourceKubegres, p.Spec.TargetKubegres} {
		var c kubegresv1.Kubegres
		if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: name}, &c); err != nil {
			return "", err
		}
		expected := p.Status.OnlineRun.SourceSpecDigest
		if name == p.Spec.TargetKubegres {
			expected = p.Status.OnlineRun.TargetSpecDigest
		}
		if expected != clusterDigest(&c) {
			return "Cluster specification changed after run snapshot.", nil
		}
		if c.Annotations[OnlineConsentAnnotation] != consent {
			return "Explicit source and target consent is missing.", nil
		}
		held := c.Annotations[onlineLockAnnotation]
		if held == lock {
			continue
		}
		if held != "" || !acquire {
			return "Source or target is not exclusively locked by this run.", nil
		}
		if c.Annotations == nil {
			c.Annotations = map[string]string{}
		}
		c.Annotations[onlineLockAnnotation] = lock
		if err := r.Update(ctx, &c); err != nil {
			return "", err
		}
	}
	return "", nil
}
func (r *Reconciler) onlineReport(ctx context.Context, p *kubegresv1.MajorUpgrade, phase kubegresv1.MajorUpgradePhase, reason string) (ctrl.Result, error) {
	p.Status.Phase = phase
	p.Status.ObservedGeneration = p.Generation
	p.Status.CurrentHook = ""
	if run := p.Status.OnlineRun; run != nil {
		if phase == kubegresv1.MajorUpgradeAborted {
			run.Stopped = true
		}
		if run.Step >= 0 && int(run.Step) < len(onlineSteps) {
			p.Status.CurrentHook = onlineSteps[run.Step]
		}
	}
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{Type: "OnlineCopy", Status: metav1.ConditionUnknown, Reason: reason, ObservedGeneration: p.Generation,
		Message: "Copy-only runner: hooks must verify PostgreSQL evidence. No routing, cleanup, retry, or automatic rollback is performed."})
	err := r.Status().Update(ctx, p)
	return ctrl.Result{RequeueAfter: pollInterval}, err
}
func (r *Reconciler) reconcileOnline(ctx context.Context, p *kubegresv1.MajorUpgrade) (ctrl.Result, error) {
	run := p.Status.OnlineRun
	if run != nil && run.Stopped {
		return ctrl.Result{}, nil
	}
	if !onlineApproved(p) {
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "ApprovalRequired")
	}
	if p.Status.PreflightRun != nil {
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "ExistingPreflightRun")
	}
	if run == nil {
		if err := validatePreflight(p.Spec); err != nil {
			return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "InvalidPlan")
		}
		if p.Spec.Strategy != kubegresv1.MajorUpgradeLogicalReplication {
			return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "InvalidStrategy")
		}
		for _, hook := range onlineHooks(p) {
			if !pinnedHookImage.MatchString(hook.Image) || hook.Script != nil || len(hook.Command) == 0 || hook.Command[0] == "" ||
				(hook.CredentialsSecret != "" && len(validation.IsDNS1123Subdomain(hook.CredentialsSecret)) != 0) {
				return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "InvalidHook")
			}
		}
		p.Status.OnlineRun = &kubegresv1.MajorUpgradeOnlineRun{Generation: p.Generation, ID: rand.Text(), Digest: planDigest(p)}
		for _, name := range []string{p.Spec.SourceKubegres, p.Spec.TargetKubegres} {
			var c kubegresv1.Kubegres
			if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: name}, &c); err != nil {
				return ctrl.Result{}, err
			}
			if name == p.Spec.SourceKubegres {
				p.Status.OnlineRun.SourceSpecDigest = clusterDigest(&c)
			} else {
				p.Status.OnlineRun.TargetSpecDigest = clusterDigest(&c)
			}
		}
		if _, err := r.onlineReport(ctx, p, kubegresv1.MajorUpgradeRunning, "RunClaimed"); err != nil {
			return ctrl.Result{}, err
		}
		run = p.Status.OnlineRun
	}
	if run.Generation != p.Generation || run.Digest != planDigest(p) || run.Step < 0 || int(run.Step) > len(onlineSteps) {
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "PlanChanged")
	}
	if problem, err := r.onlineIdentity(ctx, p, len(run.CompletedJobs) == 0 && run.Claim == ""); err != nil {
		return ctrl.Result{}, err
	} else if problem != "" {
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "IdentityOrLockMismatch")
	}
	if int(run.Step) == len(onlineSteps) {
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeCutoverReady, "CopyHooksCompleted")
	}
	if run.Step == 3 && p.Annotations["kubegres.reactive-tech.io/approve-online-freeze"] != run.ID+"/"+run.Digest {
		if run.Claim != "" {
			return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "FreezeApprovalRevoked")
		}
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeRunning, "FreezeApprovalRequired")
	}
	if run.Claim != "" {
		var job batchv1.Job
		err := r.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: onlineJobName(p)}, &job)
		if apierrors.IsNotFound(err) {
			return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "JobMissing")
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.observeOnline(ctx, p, &job)
	}
	run.Claim = rand.Text()
	if _, err := r.onlineReport(ctx, p, kubegresv1.MajorUpgradeRunning, "DispatchClaimed"); err != nil {
		return ctrl.Result{}, err
	}
	// Only this CAS winner may issue Create. A recovered claim only observes.
	var fresh kubegresv1.MajorUpgrade
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(p), &fresh); err != nil {
		return ctrl.Result{}, err
	}
	if fresh.UID != p.UID || !fresh.DeletionTimestamp.IsZero() || fresh.Status.OnlineRun == nil || fresh.Status.OnlineRun.Claim != run.Claim {
		return ctrl.Result{}, nil
	}
	if !onlineApproved(&fresh) || fresh.Generation != run.Generation || planDigest(&fresh) != run.Digest || fresh.Status.OnlineRun.Stopped || (run.Step == 3 && fresh.Annotations["kubegres.reactive-tech.io/approve-online-freeze"] != run.ID+"/"+run.Digest) {
		return r.onlineReport(ctx, &fresh, kubegresv1.MajorUpgradeAborted, "PlanChanged")
	}
	if problem, err := r.onlineIdentity(ctx, &fresh, false); err != nil {
		return ctrl.Result{}, err
	} else if problem != "" {
		return r.onlineReport(ctx, &fresh, kubegresv1.MajorUpgradeAborted, "IdentityOrLockMismatch")
	}
	job := onlineJob(&fresh)
	if err := r.createJob(ctx, job); err != nil {
		return ctrl.Result{}, fmt.Errorf("online Job create unacknowledged; durable claim will only observe")
	}
	return r.observeOnline(ctx, &fresh, job)
}
func onlineJob(p *kubegresv1.MajorUpgrade) *batchv1.Job {
	run := p.Status.OnlineRun
	template := p.DeepCopy()
	template.Status.PreflightRun = &kubegresv1.MajorUpgradePreflightRun{Generation: run.Generation, DispatchID: run.Claim}
	template.Spec.Preflight = onlineHooks(p)[run.Step]
	job := preflightJob(template)
	group := int64(65532)
	job.Spec.Template.Spec.SecurityContext.FSGroup = &group
	job.Name = onlineJobName(p)
	container := &job.Spec.Template.Spec.Containers[0]
	container.Name = onlineSteps[run.Step]
	container.Env = []corev1.EnvVar{{Name: "KUBEGRES_RUN_ID", Value: run.ID}, {Name: "KUBEGRES_PLAN_DIGEST", Value: run.Digest}, {Name: "KUBEGRES_STEP", Value: container.Name}}
	if secret := template.Spec.Preflight.CredentialsSecret; secret != "" {
		job.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "credentials", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, DefaultMode: func() *int32 { v := int32(0440); return &v }()}}}}
		container.VolumeMounts = []corev1.VolumeMount{{Name: "credentials", MountPath: "/credentials", ReadOnly: true}}
	}
	return job
}
func (r *Reconciler) observeOnline(ctx context.Context, p *kubegresv1.MajorUpgrade, j *batchv1.Job) (ctrl.Result, error) {
	run := p.Status.OnlineRun
	owner := metav1.GetControllerOf(j)
	if owner == nil || owner.UID != p.UID || owner.Name != p.Name || owner.Kind != "MajorUpgrade" || owner.APIVersion != kubegresv1.GroupVersion.String() || j.UID == "" ||
		j.Annotations[dispatchAnnotation] != run.Claim || j.Annotations[generationAnnotation] != fmt.Sprint(run.Generation) ||
		(run.JobUID != "" && run.JobUID != string(j.UID)) || !j.DeletionTimestamp.IsZero() {
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "JobMismatch")
	}
	run.JobUID = string(j.UID)
	if jobCondition(j, batchv1.JobFailed) || jobCondition(j, batchv1.JobFailureTarget) {
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeAborted, "JobFailed")
	}
	if jobCondition(j, batchv1.JobComplete) {
		run.CompletedJobs = append(run.CompletedJobs, string(j.UID))
		run.Step++
		run.Claim = ""
		run.JobUID = ""
		return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeRunning, "StepCheckpointed")
	}
	return r.onlineReport(ctx, p, kubegresv1.MajorUpgradeRunning, "JobRunning")
}
