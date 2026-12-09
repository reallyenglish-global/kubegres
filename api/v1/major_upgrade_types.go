package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// MajorUpgradeStrategy selects the user-controlled data migration mechanism.
type MajorUpgradeStrategy string

const (
	MajorUpgradeLogicalReplication MajorUpgradeStrategy = "logical-replication"
	MajorUpgradeDumpRestore        MajorUpgradeStrategy = "dump-restore"
)

// MajorUpgradePhase describes the controller-visible lifecycle of a planned upgrade.
type MajorUpgradePhase string

const (
	MajorUpgradePending      MajorUpgradePhase = "Pending"
	MajorUpgradeRunning      MajorUpgradePhase = "Running"
	MajorUpgradeCutoverReady MajorUpgradePhase = "CutoverReady"
	MajorUpgradeCompleted    MajorUpgradePhase = "Completed"
	MajorUpgradeAborted      MajorUpgradePhase = "Aborted"
)

// MajorUpgradeHook is deliberately a small, transparent execution contract.
// Kubegres does not invent pg_upgrade, logical-replication, or application
// cutover commands; the owner supplies those commands or a ConfigMap script.
type MajorUpgradeHook struct {
	// CredentialsSecret explicitly mounts a service/credential file bundle read-only
	// at /credentials. Nothing is inherited from either database workload.
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
	// Image is the image in which the hook runs.
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// Command and Args are passed to the hook container.
	Command []string `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Script mounts one ConfigMap key as a file. This is the recommended way to
	// keep deployment-specific credentials, endpoints, and policy outside the CR.
	Script *KubegresCronTaskScript `json:"script,omitempty"`
}

// MajorUpgradeSpec describes a separate destination cluster and an explicit
// operator-controlled migration. Changing Kubegres.spec.image remains a minor
// upgrade operation and cannot start this workflow.
type MajorUpgradeSpec struct {
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:MinLength=1
	SourceKubegres string `json:"sourceKubegres"`
	// SourceUID pins the source object for controller-run preflight.
	SourceUID string `json:"sourceUID,omitempty"`
	// TargetKubegres names the existing destination in the plan namespace.
	TargetKubegres string `json:"targetKubegres,omitempty"`
	// TargetUID pins the destination object for controller-run preflight.
	TargetUID string `json:"targetUID,omitempty"`
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:MinLength=1
	SourceImage string `json:"sourceImage"`
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:MinLength=1
	TargetImage string `json:"targetImage"`
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:Enum=logical-replication;dump-restore
	Strategy MajorUpgradeStrategy `json:"strategy"`
	// Hooks run in order. The operator records their lifecycle but does not
	// replace their commands or silently mutate the source cluster.
	//+kubebuilder:validation:Required
	Preflight MajorUpgradeHook `json:"preflight"`
	//+kubebuilder:validation:Required
	Bootstrap MajorUpgradeHook `json:"bootstrap"`
	//+kubebuilder:validation:Required
	Copy MajorUpgradeHook `json:"copy"`
	//+kubebuilder:validation:Required
	Validate MajorUpgradeHook `json:"validate"`
	//+kubebuilder:validation:Required
	Cutover MajorUpgradeHook  `json:"cutover"`
	Cleanup *MajorUpgradeHook `json:"cleanup,omitempty"`
}

// MajorUpgradePreflightRun is a write-ahead dispatch claim. Once recorded,
// this plan UID has spent its only create attempt, even if no Job is observed.
// +kubebuilder:validation:XValidation:rule="self.generation == oldSelf.generation && self.dispatchID == oldSelf.dispatchID",message="preflight dispatch identity is immutable"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.jobUID) || (has(self.jobUID) && self.jobUID == oldSelf.jobUID)",message="observed preflight Job UID is immutable"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.finished) || !oldSelf.finished || (has(self.finished) && self.finished)",message="finished preflight cannot be reopened"
type MajorUpgradePreflightRun struct {
	Generation int64  `json:"generation"`
	DispatchID string `json:"dispatchID"`
	JobUID     string `json:"jobUID,omitempty"`
	Finished   bool   `json:"finished,omitempty"`
}

// MajorUpgradeOnlineRun is a durable, copy-only execution journal. A missing
// claimed Job consumes the attempt; it is never replayed. Locks are retained.
// +kubebuilder:validation:XValidation:rule="self.generation == oldSelf.generation && self.id == oldSelf.id && self.digest == oldSelf.digest && self.sourceSpecDigest == oldSelf.sourceSpecDigest && self.targetSpecDigest == oldSelf.targetSpecDigest",message="online run snapshot is immutable"
// +kubebuilder:validation:XValidation:rule="self.step == oldSelf.step || self.step == oldSelf.step + 1",message="online steps cannot rewind or skip"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.stopped) || !oldSelf.stopped || (has(self.stopped) && self.stopped)",message="stopped online run cannot reopen"
// +kubebuilder:validation:XValidation:rule="self.step != oldSelf.step || !has(oldSelf.claim) || size(oldSelf.claim) == 0 || (has(self.claim) && self.claim == oldSelf.claim)",message="claimed step cannot be replayed"
// +kubebuilder:validation:XValidation:rule="self.step != oldSelf.step || !has(oldSelf.jobUID) || size(oldSelf.jobUID) == 0 || (has(self.jobUID) && self.jobUID == oldSelf.jobUID)",message="observed online Job UID cannot change"
type MajorUpgradeOnlineRun struct {
	SourceSpecDigest string `json:"sourceSpecDigest"`
	TargetSpecDigest string `json:"targetSpecDigest"`
	Generation       int64  `json:"generation"`
	ID               string `json:"id"`
	Digest           string `json:"digest"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4
	Step          int32    `json:"step"`
	Claim         string   `json:"claim,omitempty"`
	JobUID        string   `json:"jobUID,omitempty"`
	Stopped       bool     `json:"stopped,omitempty"`
	CompletedJobs []string `json:"completedJobs,omitempty"`
}

type MajorUpgradeStatus struct {
	OnlineRun          *MajorUpgradeOnlineRun    `json:"onlineRun,omitempty"`
	Phase              MajorUpgradePhase         `json:"phase,omitempty"`
	CurrentHook        string                    `json:"currentHook,omitempty"`
	ObservedGeneration int64                     `json:"observedGeneration,omitempty"`
	Conditions         []metav1.Condition        `json:"conditions,omitempty"`
	PreflightRun       *MajorUpgradePreflightRun `json:"preflightRun,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.preflightRun) || (has(self.status) && has(self.status.preflightRun))",message="preflight dispatch claim cannot be cleared"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.onlineRun) || (has(self.status) && has(self.status.onlineRun))",message="online run claim cannot be cleared"
// +kubebuilder:resource:shortName=pgmajor
// +kubebuilder:printcolumn:name="Source",type="string",JSONPath=".spec.sourceKubegres"
// +kubebuilder:printcolumn:name="Target",type="string",JSONPath=".spec.targetImage"
// +kubebuilder:printcolumn:name="Strategy",type="string",JSONPath=".spec.strategy"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
type MajorUpgrade struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MajorUpgradeSpec   `json:"spec"`
	Status            MajorUpgradeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type MajorUpgradeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MajorUpgrade `json:"items"`
}

func init() { SchemeBuilder.Register(&MajorUpgrade{}, &MajorUpgradeList{}) }
