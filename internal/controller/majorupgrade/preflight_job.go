package majorupgrade

import (
	"crypto/sha256"
	"fmt"
	"regexp"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	kubegresv1 "reactive-tech.io/kubegres/api/v1"
)

const (
	dispatchAnnotation      = "kubegres.reactive-tech.io/preflight-dispatch"
	generationAnnotation    = "kubegres.reactive-tech.io/preflight-generation"
	preflightServiceAccount = "kubegres-major-upgrade-preflight"
)

var pinnedHookImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[0-9a-f]{64}$`)

func validatePreflight(spec kubegresv1.MajorUpgradeSpec) error {
	if err := Validate(spec); err != nil {
		return err
	}
	if len(validation.IsDNS1123Subdomain(spec.SourceKubegres)) != 0 || len(validation.IsDNS1123Subdomain(spec.TargetKubegres)) != 0 ||
		spec.SourceKubegres == spec.TargetKubegres || spec.SourceUID == "" || spec.TargetUID == "" || spec.SourceUID == spec.TargetUID {
		return fmt.Errorf("preflight requires distinct same-namespace source and target names and UIDs")
	}
	if !pinnedHookImage.MatchString(spec.Preflight.Image) {
		return fmt.Errorf("preflight requires a SHA-256 digest-pinned hook image")
	}
	if spec.Preflight.Script != nil || len(spec.Preflight.Command) == 0 || spec.Preflight.Command[0] == "" {
		return fmt.Errorf("preflight requires an explicit command; ConfigMap-backed preflight scripts are not executed")
	}
	return nil
}

// One Job name per plan UID, including across plan generation changes.
func preflightJobName(uid types.UID) string {
	hash := sha256.Sum256([]byte(uid))
	return fmt.Sprintf("pgmajor-preflight-%x", hash[:20])
}

func preflightJob(plan *kubegresv1.MajorUpgrade) *batchv1.Job {
	hook := plan.Spec.Preflight
	run := plan.Status.PreflightRun
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: preflightJobName(plan.UID), Namespace: plan.Namespace,
			Annotations: map[string]string{dispatchAnnotation: run.DispatchID, generationAnnotation: fmt.Sprint(run.Generation)},
			// No blockOwnerDeletion flag: this owner reference does not need
			// access to the plan's finalizers. The Job has no automatic TTL.
			OwnerReferences: []metav1.OwnerReference{{APIVersion: kubegresv1.GroupVersion.String(), Kind: "MajorUpgrade", Name: plan.Name, UID: plan.UID, Controller: ptr.To(true)}},
		},
		Spec: batchv1.JobSpec{
			Parallelism: ptr.To(int32(1)), Completions: ptr.To(int32(1)), BackoffLimit: ptr.To(int32(0)),
			PodReplacementPolicy: ptr.To(batchv1.Failed), ActiveDeadlineSeconds: ptr.To(int64(300)),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				ServiceAccountName: preflightServiceAccount, AutomountServiceAccountToken: ptr.To(false),
				RestartPolicy: corev1.RestartPolicyNever, EnableServiceLinks: ptr.To(false),
				SecurityContext: &corev1.PodSecurityContext{
					RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532)), RunAsGroup: ptr.To(int64(65532)),
					SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Containers: []corev1.Container{{
					Name: "preflight", Image: hook.Image, Command: hook.Command, Args: hook.Args,
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
						Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
					},
				}},
			}},
		},
	}
}
