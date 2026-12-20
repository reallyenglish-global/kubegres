package majorupgrade

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"reflect"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	kubegresv1 "reactive-tech.io/kubegres/api/v1"
)

const (
	ApprovalAnnotation = "kubegres.reactive-tech.io/approve-preflight"
	preflightCondition = "Preflight"
	pollInterval       = 5 * time.Second
)

// Reconciler owns MajorUpgrade status and its opted-in one-shot Jobs. The
// legacy approval remains preflight-only; online-copy has a separate opt-in.
// Reader must bypass the informer cache: a stale read is not evidence that a
// Job is absent or that a particular generation is still approved.
type Reconciler struct {
	client.Client
	Reader    client.Reader
	Namespace string
	createJob func(context.Context, *batchv1.Job) error
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	httpClient := *mgr.GetHTTPClient()
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	batch, err := batchclient.NewForConfigAndClient(mgr.GetConfig(), &httpClient)
	if err != nil {
		return err
	}
	r.createJob = submitJob(batch.RESTClient())
	return ctrl.NewControllerManagedBy(mgr).
		For(&kubegresv1.MajorUpgrade{}).
		WithEventFilter(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})).
		Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Namespace == "" || req.Namespace != r.Namespace {
		return ctrl.Result{}, nil
	}
	var plan kubegresv1.MajorUpgrade
	if err := r.Reader.Get(ctx, req.NamespacedName, &plan); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !plan.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if _, online := plan.Annotations[OnlineApprovalAnnotation]; online || plan.Status.OnlineRun != nil {
		return r.reconcileOnline(ctx, &plan)
	}
	if run := plan.Status.PreflightRun; run != nil {
		if run.Generation != plan.Generation {
			return r.stop(ctx, &plan, "PlanChanged", "Plan changed after dispatch was claimed; this plan UID cannot launch another Job.")
		}
		if run.Finished {
			return ctrl.Result{}, nil
		}
		return r.observe(ctx, &plan)
	}
	if _, optedIn := plan.Annotations[ApprovalAnnotation]; !optedIn {
		// Existing plans may be managed by an external runner. Do not even
		// take ownership of their status without explicit controller opt-in.
		return ctrl.Result{}, nil
	}
	if !approved(&plan) {
		return r.report(ctx, &plan, kubegresv1.MajorUpgradePending, metav1.ConditionFalse, "ApprovalRequired",
			"Preflight approval must match this plan UID and generation.")
	}
	if err := validatePreflight(plan.Spec); err != nil {
		return r.report(ctx, &plan, kubegresv1.MajorUpgradePending, metav1.ConditionFalse, "InvalidPlan", err.Error())
	}
	if problem, err := r.identityProblem(ctx, &plan); err != nil {
		return ctrl.Result{}, err
	} else if problem != "" {
		result, err := r.report(ctx, &plan, kubegresv1.MajorUpgradePending, metav1.ConditionFalse, "IdentityMismatch", problem)
		if err == nil {
			result.RequeueAfter = pollInterval
		}
		return result, err
	}
	return r.dispatch(ctx, &plan)
}

func approved(plan *kubegresv1.MajorUpgrade) bool {
	return plan.UID != "" && plan.Generation > 0 && plan.Annotations[ApprovalAnnotation] == fmt.Sprintf("%s/%d", plan.UID, plan.Generation)
}

func (r *Reconciler) identityProblem(ctx context.Context, plan *kubegresv1.MajorUpgrade) (string, error) {
	spec := plan.Spec
	for _, ref := range []struct{ role, name, uid, image string }{
		{"source", spec.SourceKubegres, spec.SourceUID, spec.SourceImage},
		{"target", spec.TargetKubegres, spec.TargetUID, spec.TargetImage},
	} {
		var cluster kubegresv1.Kubegres
		err := r.Reader.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: ref.name}, &cluster)
		if apierrors.IsNotFound(err) {
			return ref.role + " Kubegres was not found in the plan namespace.", nil
		}
		if err != nil {
			return "", err
		}
		if !cluster.DeletionTimestamp.IsZero() || string(cluster.UID) != ref.uid || cluster.Spec.Image != ref.image {
			return ref.role + " Kubegres UID or declared image does not match, or the object is being deleted.", nil
		}
	}
	return "", nil
}

func (r *Reconciler) dispatch(ctx context.Context, plan *kubegresv1.MajorUpgrade) (ctrl.Result, error) {
	// Status().Update compares resourceVersion. Only the call that writes the
	// new claim may deliberately issue Create, never a reader of that claim.
	plan.Status.PreflightRun = &kubegresv1.MajorUpgradePreflightRun{Generation: plan.Generation, DispatchID: rand.Text()}
	setCondition(plan, kubegresv1.MajorUpgradeRunning, metav1.ConditionUnknown, "DispatchClaimed",
		"One create attempt is reserved. Only Kubegres object UIDs and declared image tags were checked, not PostgreSQL.")
	if err := r.Status().Update(ctx, plan); err != nil {
		return ctrl.Result{}, err
	}

	// Check the plan again after the claim. Loss of approval, edits, or failure
	// to re-read consume this attempt. The reads and Job create are not atomic.
	var fresh kubegresv1.MajorUpgrade
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(plan), &fresh); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fresh.UID != plan.UID || !fresh.DeletionTimestamp.IsZero() || fresh.Status.PreflightRun == nil ||
		fresh.Status.PreflightRun.DispatchID != plan.Status.PreflightRun.DispatchID || fresh.Status.PreflightRun.Finished {
		return ctrl.Result{}, nil
	}
	if fresh.Generation != plan.Generation {
		return r.stop(ctx, &fresh, "PlanChanged", "Plan changed after dispatch was claimed; this plan UID cannot launch another Job.")
	}
	if !approved(&fresh) {
		return r.stop(ctx, &fresh, "ApprovalRevoked", "Approval was removed before the Job create request.")
	}
	if problem, err := r.identityProblem(ctx, &fresh); err != nil {
		return ctrl.Result{}, err
	} else if problem != "" {
		return r.stop(ctx, &fresh, "IdentityMismatch", problem)
	}
	job := preflightJob(&fresh)
	if err := r.createJob(ctx, job); err != nil {
		// The API may have accepted the request even if its response was lost.
		// The next reconcile reads by name and proves ownership, never reissues.
		return ctrl.Result{}, fmt.Errorf("preflight Job create not acknowledged; checking the durable claim")
	}
	return r.observeJob(ctx, &fresh, job)
}

func (r *Reconciler) observe(ctx context.Context, plan *kubegresv1.MajorUpgrade) (ctrl.Result, error) {
	var job batchv1.Job
	err := r.Reader.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: preflightJobName(plan.UID)}, &job)
	if apierrors.IsNotFound(err) {
		return r.stop(ctx, plan, "JobMissing", "Dispatch was claimed but no Job is observable; outcome is unknown and will not be retried.")
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return r.observeJob(ctx, plan, &job)
}

func (r *Reconciler) observeJob(ctx context.Context, plan *kubegresv1.MajorUpgrade, job *batchv1.Job) (ctrl.Result, error) {
	run := plan.Status.PreflightRun
	owner := metav1.GetControllerOf(job)
	if owner == nil || owner.APIVersion != kubegresv1.GroupVersion.String() || owner.Kind != "MajorUpgrade" ||
		owner.Name != plan.Name || owner.UID != plan.UID || job.UID == "" ||
		job.Annotations[dispatchAnnotation] != run.DispatchID ||
		job.Annotations[generationAnnotation] != fmt.Sprint(run.Generation) ||
		(run.JobUID != "" && run.JobUID != string(job.UID)) {
		return r.stop(ctx, plan, "JobMismatch", "The Job does not match the claimed owner, generation, dispatch ID, or observed Job UID.")
	}
	previous := plan.Status.DeepCopy()
	run.JobUID = string(job.UID)
	var result ctrl.Result
	switch {
	case !job.DeletionTimestamp.IsZero():
		setStopped(plan, "JobMissing", "The claimed Job is being deleted; its outcome will not be accepted or retried.")
	case jobCondition(job, batchv1.JobComplete) && (jobCondition(job, batchv1.JobFailed) || jobCondition(job, batchv1.JobFailureTarget)):
		setStopped(plan, "JobAmbiguous", "The claimed Job reported contradictory terminal conditions.")
	case jobCondition(job, batchv1.JobFailed) || jobCondition(job, batchv1.JobFailureTarget):
		setStopped(plan, "JobFailed", "The claimed Job failed; no further hook will run.")
	case jobCondition(job, batchv1.JobComplete):
		run.Finished = true
		setCondition(plan, kubegresv1.MajorUpgradePending, metav1.ConditionTrue, "JobCompleted",
			"Only the preflight Job completed. PostgreSQL readiness and migration safety are unverified; no further hook will run.")
	default:
		setCondition(plan, kubegresv1.MajorUpgradeRunning, metav1.ConditionUnknown, "JobRunning", "Waiting for the claimed Job; no database readiness has been verified.")
		result.RequeueAfter = pollInterval
	}
	return result, r.updateStatus(ctx, plan, previous)
}

func jobCondition(job *batchv1.Job, kind batchv1.JobConditionType) bool {
	for _, cond := range job.Status.Conditions {
		if cond.Type == kind && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func setCondition(plan *kubegresv1.MajorUpgrade, phase kubegresv1.MajorUpgradePhase, status metav1.ConditionStatus, reason, message string) {
	plan.Status.Phase = phase
	plan.Status.ObservedGeneration = plan.Generation
	plan.Status.CurrentHook = ""
	if plan.Status.PreflightRun != nil {
		plan.Status.CurrentHook = "preflight"
	}
	meta.SetStatusCondition(&plan.Status.Conditions, metav1.Condition{
		Type: preflightCondition, Status: status, ObservedGeneration: plan.Generation, Reason: reason, Message: message,
	})
}

func setStopped(plan *kubegresv1.MajorUpgrade, reason, message string) {
	plan.Status.PreflightRun.Finished = true
	setCondition(plan, kubegresv1.MajorUpgradeAborted, metav1.ConditionFalse, reason, message)
}

func (r *Reconciler) stop(ctx context.Context, plan *kubegresv1.MajorUpgrade, reason, message string) (ctrl.Result, error) {
	previous := plan.Status.DeepCopy()
	setStopped(plan, reason, message)
	return ctrl.Result{}, r.updateStatus(ctx, plan, previous)
}

func (r *Reconciler) report(ctx context.Context, plan *kubegresv1.MajorUpgrade, phase kubegresv1.MajorUpgradePhase, status metav1.ConditionStatus, reason, message string) (ctrl.Result, error) {
	previous := plan.Status.DeepCopy()
	setCondition(plan, phase, status, reason, message)
	return ctrl.Result{}, r.updateStatus(ctx, plan, previous)
}

func (r *Reconciler) updateStatus(ctx context.Context, plan *kubegresv1.MajorUpgrade, previous *kubegresv1.MajorUpgradeStatus) error {
	if reflect.DeepEqual(*previous, plan.Status) {
		return nil
	}
	return r.Status().Update(ctx, plan)
}
