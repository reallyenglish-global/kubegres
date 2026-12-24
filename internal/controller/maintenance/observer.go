package maintenance

import (
	"context"
	"crypto/rand"
	"reflect"
	"strings"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	v1 "reactive-tech.io/kubegres/api/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	approval = "kubegres.reactive-tech.io/approve-maintenance"
	resume   = "kubegres.reactive-tech.io/resume-maintenance"
	abort    = "kubegres.reactive-tech.io/abort-maintenance"
	poll     = 5 * time.Second
)

// Observer only writes operation status and warning events. Reader must be
// uncached: the ordinary reconciler consults the same records before enforcement.
type Observer struct {
	client.Client
	Reader    client.Reader
	Namespace string
	Recorder  record.EventRecorder
}

func identity(op *v1.MaintenanceOperation, db *v1.Kubegres) string {
	return string(op.UID) + ":" + string(db.UID) + ":1"
}

func approved(op *v1.MaintenanceOperation, db *v1.Kubegres) bool {
	return op.UID != "" && db.UID != "" && op.Generation == 1 && op.Spec.KubegresRef.Name == db.Name && op.Annotations[approval] == identity(op, db) && strings.TrimSpace(op.Spec.RequesterIdentity) != "" && strings.TrimSpace(op.Spec.ApprovalReference) != ""
}

// A previously bound operation keeps its hold even on loss of approval or
// spec edits. Abort must be persisted before the ordinary loop can resume.
func holds(op *v1.MaintenanceOperation, db *v1.Kubegres, now time.Time) bool {
	if !IsActive(op) || !now.Before(op.Spec.ExpiresAt.Time) {
		return false
	}
	if op.Status.OperationID != "" {
		return op.Status.OperationID == identity(op, db)
	}
	return approved(op, db)
}

func (r *Observer) Held(ctx context.Context, db *v1.Kubegres) (bool, error) {
	if db.Namespace != r.Namespace {
		return false, nil
	}
	var ops v1.MaintenanceOperationList
	if err := r.Reader.List(ctx, &ops, client.InNamespace(db.Namespace)); err != nil {
		return true, err
	}
	for i := range ops.Items {
		if holds(&ops.Items[i], db, time.Now()) {
			return true, nil
		}
	}
	return false, nil
}

func (r *Observer) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Namespace == "" || req.Namespace != r.Namespace {
		return ctrl.Result{}, nil
	}
	var op v1.MaintenanceOperation
	if err := r.Reader.Get(ctx, req.NamespacedName, &op); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !IsActive(&op) || !op.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	prev := op.DeepCopy().Status
	now := time.Now()
	phase, reason, class, err := r.evaluate(ctx, &op, now)
	if err != nil {
		// A lost observation must invalidate any prior positive condition. Do not
		// silently resume when the API recovers.
		phase, reason, class = v1.MaintenancePhaseManualIntervention, "EvidenceUnavailable", Unknown
	}
	s := &op.Status
	s.Phase = phase
	s.Classification = string(class)
	paused := phase == v1.MaintenancePhaseManualIntervention
	condition := meta.Condition{Type: "Observation", Status: meta.ConditionFalse, Reason: reason, Message: "No drain or promotion is authorized", ObservedGeneration: op.Generation, LastTransitionTime: meta.NewTime(now)}
	if reason == "TopologyObserved" {
		condition.Status = meta.ConditionTrue
	}
	apimeta.SetStatusCondition(&s.Conditions, condition)
	if !reflect.DeepEqual(prev, *s) || resumeRequested(&op) {
		evidence := map[string]string{"classification": string(class), "requester": op.Spec.RequesterIdentity, "approval": op.Spec.ApprovalReference}
		if paused {
			evidence["resumeToken"] = rand.Text()
		}
		RecordHistory(&op, now, phase, reason, evidence)
		if err := r.persist(ctx, &op, prev); err != nil {
			return ctrl.Result{}, err
		}
		if paused && r.Recorder != nil {
			r.Recorder.Event(&op, core.EventTypeWarning, reason, "Maintenance paused; investigate and explicitly resume or abort")
		}
	}
	if !IsActive(&op) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: poll}, nil
}

// Retry metadata conflicts without re-sampling transient disruption evidence.
// Never transplant a pause onto a replacement or overwrite a newer decision.
func (r *Observer) persist(ctx context.Context, op *v1.MaintenanceOperation, prev v1.MaintenanceOperationStatus) error {
	if op.Status.Phase != v1.MaintenancePhaseManualIntervention {
		return r.Status().Update(ctx, op)
	}
	var conflict error
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if conflict != nil {
			var current v1.MaintenanceOperation
			if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(op), &current); err != nil {
				return err
			}
			if current.UID != op.UID || !current.DeletionTimestamp.IsZero() || !IsActive(&current) || !reflect.DeepEqual(current.Status, prev) {
				return conflict
			}
			current.Status = op.Status
			*op = current
		}
		conflict = r.Status().Update(ctx, op)
		return conflict
	})
}

func resumeRequested(op *v1.MaintenanceOperation) bool {
	h := op.Status.History
	return op.Status.Phase == v1.MaintenancePhaseManualIntervention && len(h) > 0 && op.Annotations[resume] != "" && op.Annotations[resume] == h[len(h)-1].Evidence["resumeToken"]
}

func (r *Observer) evaluate(ctx context.Context, op *v1.MaintenanceOperation, now time.Time) (v1.MaintenancePhase, string, Classification, error) {
	const pause = v1.MaintenancePhaseManualIntervention
	if op.UID != "" && op.Annotations[abort] == string(op.UID) {
		return v1.MaintenancePhaseAborted, "Aborted", Unknown, nil
	}
	if !now.Before(op.Spec.ExpiresAt.Time) {
		return v1.MaintenancePhaseClosed, "Expired", Unknown, nil
	}
	if ValidateOperation(op, now) != nil {
		return pause, "InvalidOperation", Unknown, nil
	}
	var db v1.Kubegres
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: op.Namespace, Name: op.Spec.KubegresRef.Name}, &db); err != nil {
		return pause, "ClusterMissing", Unknown, client.IgnoreNotFound(err)
	}
	s := &op.Status
	if s.OperationID == "" && op.Annotations[approval] == "" && (s.Phase == "" || s.Phase == v1.MaintenancePhasePending) {
		return v1.MaintenancePhasePending, "AwaitingApproval", Unknown, nil
	}
	if !approved(op, &db) || !db.DeletionTimestamp.IsZero() || s.OperationID != "" && s.OperationID != identity(op, &db) {
		return pause, "ApprovalOrIdentityMismatch", Unknown, nil
	}
	if s.OperationID == "" {
		s.OperationID = identity(op, &db)
		s.ObservedKubegresGeneration = db.Generation
		if db.Spec.Replicas != nil {
			s.DesiredReplicas = *db.Spec.Replicas
		}
	}
	if s.Phase == pause && len(s.History) > 0 {
		last := s.History[len(s.History)-1]
		if !resumeRequested(op) {
			return pause, last.Message, Classification(s.Classification), nil
		}
	} else if s.Phase != "" && s.Phase != v1.MaintenancePhasePending {
		return pause, "UnsupportedPhase", Unknown, nil
	}
	if db.Spec.Replicas == nil || *db.Spec.Replicas != s.DesiredReplicas {
		return pause, "ScaleDeferred", Unknown, nil
	}
	if db.Generation != s.ObservedKubegresGeneration || db.Status.BlockingOperation.OperationId != "" {
		return pause, "ClusterChangedOrBusy", Unknown, nil
	}
	var ops v1.MaintenanceOperationList
	if err := r.Reader.List(ctx, &ops, client.InNamespace(db.Namespace)); err != nil {
		return pause, "", Unknown, err
	}
	for i := range ops.Items {
		other := &ops.Items[i]
		if other.UID != op.UID && holds(other, &db, now) {
			return pause, "ConflictingMaintenance", Unknown, nil
		}
	}
	var plans v1.MajorUpgradeList
	if err := r.Reader.List(ctx, &plans, client.InNamespace(db.Namespace)); err != nil {
		return pause, "", Unknown, err
	}
	for _, plan := range plans.Items {
		if (plan.Spec.SourceKubegres == db.Name || plan.Spec.TargetKubegres == db.Name) && plan.Status.Phase != v1.MajorUpgradeCompleted && plan.Status.Phase != v1.MajorUpgradeAborted {
			return pause, "ConflictingUpgrade", Unknown, nil
		}
	}
	reason, class, err := r.observePods(ctx, &db, op, now)
	if reason != "" || err != nil {
		return pause, reason, class, err
	}
	return v1.MaintenancePhasePending, "TopologyObserved", Unknown, nil
}

// Follow both owner UIDs. Backup and custom-task Pods share the app label.
func (r *Observer) observePods(ctx context.Context, db *v1.Kubegres, op *v1.MaintenanceOperation, now time.Time) (string, Classification, error) {
	var pods core.PodList
	if err := r.Reader.List(ctx, &pods, client.InNamespace(db.Namespace), client.MatchingLabels{"app": db.Name}); err != nil {
		return "", Unknown, err
	}
	nodeNames := map[string]string{}
	// Collect evidence across the owned Pods before choosing a stop reason.
	// A readiness loss elsewhere must not mask a witnessed eviction.
	var unavailable, disrupted, evicted bool
	for i := range pods.Items {
		pod := &pods.Items[i]
		ref := meta.GetControllerOf(pod)
		if ref == nil || ref.Kind != "StatefulSet" {
			continue
		}
		var sts apps.StatefulSet
		if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: db.Namespace, Name: ref.Name}, &sts); err != nil {
			return "MissingOwner", Unknown, client.IgnoreNotFound(err)
		}
		if !meta.IsControlledBy(&sts, db) {
			continue
		}
		role := pod.Labels["replicationRole"]
		if sts.UID != ref.UID || !sts.DeletionTimestamp.IsZero() || sts.Labels["replicationRole"] != role || (role != "primary" && role != "replica") || nodeNames[role] != "" || pod.Spec.NodeName == "" {
			return "AmbiguousTopology", Unknown, nil
		}
		nodeNames[role] = pod.Spec.NodeName
		podReady := false
		for _, c := range pod.Status.Conditions {
			if c.Type == core.PodReady {
				podReady = c.Status == core.ConditionTrue
			}
			if c.Type == core.DisruptionTarget && c.Status == core.ConditionTrue {
				disrupted = true
				evicted = evicted || c.Reason == ReasonEvictionByEvictionAPI
			}
		}
		unavailable = unavailable || !podReady || !pod.DeletionTimestamp.IsZero()
	}
	if disrupted {
		// Observation never grants a drain permit, including on the target.
		class := Unknown
		if evicted {
			class = ClassifyPodLoss(Input{Now: now, DisruptionReason: ReasonEvictionByEvictionAPI}).Class
		}
		return "UnexpectedDisruption", class, nil
	}
	// Check node health only after collecting disruption evidence from owned Pods.
	roles := map[string]string{}
	targetFound := false
	for _, role := range []string{"primary", "replica"} {
		nodeName := nodeNames[role]
		if nodeName == "" {
			continue
		}
		var node core.Node
		if err := r.Reader.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err != nil {
			return "MissingNode", Unknown, client.IgnoreNotFound(err)
		}
		ready := false
		for _, c := range node.Status.Conditions {
			if c.Type == core.NodeReady {
				ready = c.Status == core.ConditionTrue
			}
		}
		if !ready || node.UID == "" || !node.DeletionTimestamp.IsZero() {
			return "NodeUnavailable", Unknown, nil
		}
		roles[role] = string(node.UID)
		target := op.Spec.TargetNode
		if string(node.UID) == target.UID && (target.Name == "" || node.Name == target.Name) {
			targetFound = true
		}
	}
	if unavailable {
		return "PodUnavailable", Unknown, nil
	}
	if !targetFound || op.Status.DesiredReplicas != 2 || len(roles) != 2 || roles["primary"] == roles["replica"] {
		return "TopologyUnverified", Unknown, nil
	}
	return "", Unknown, nil
}
