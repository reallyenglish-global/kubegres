package resources_count_spec

import (
	"crypto/sha256"
	"fmt"
	"slices"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	postgresV1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	cronTaskManagedByLabel = "kubegres.reactive-tech.io/cron-task"
	cronTaskNameLabel      = "kubegres.reactive-tech.io/cron-task-name"
	// cronTaskOwnerLabel identifies the Kubegres a cron task CronJob belongs
	// to. It scopes EnforceSpec's CronJob listing so a reconcile only fetches
	// this Kubegres's own cron task CronJobs instead of every CronJob in the
	// namespace.
	cronTaskOwnerLabel    = "kubegres.reactive-tech.io/name"
	cronTaskContainerName = "kubegres-task"
	cronTaskScriptVolume  = "kubegres-task-script"
)

// CronTasksCountSpecEnforcer reconciles the independent CronJobs declared in
// spec.cronTasks. Backup remains managed by BackUpCronJobCountSpecEnforcer.
type CronTasksCountSpecEnforcer struct {
	kubegresContext ctx.KubegresContext
}

func CreateCronTasksCountSpecEnforcer(kubegresContext ctx.KubegresContext) CronTasksCountSpecEnforcer {
	return CronTasksCountSpecEnforcer{kubegresContext: kubegresContext}
}

func (r *CronTasksCountSpecEnforcer) EnforceSpec() error {
	wanted := make(map[string]postgresV1.KubegresCronTask, len(r.kubegresContext.Kubegres.Spec.CronTasks))
	for _, task := range r.kubegresContext.Kubegres.Spec.CronTasks {
		wanted[cronTaskName(r.kubegresContext.Kubegres.Name, task.Name)] = task
	}

	var deployed batch.CronJobList
	if err := r.kubegresContext.Client.List(r.kubegresContext.Ctx, &deployed,
		client.InNamespace(r.kubegresContext.Kubegres.Namespace),
		client.MatchingLabels{cronTaskOwnerLabel: r.kubegresContext.Kubegres.Name}); err != nil {
		return err
	}
	for i := range deployed.Items {
		cronJob := &deployed.Items[i]
		if !r.isManagedCronTask(cronJob) {
			continue
		}
		if _, ok := wanted[cronJob.Name]; !ok {
			if err := r.kubegresContext.Client.Delete(r.kubegresContext.Ctx, cronJob); err != nil {
				return err
			}
		}
	}

	for _, task := range r.kubegresContext.Kubegres.Spec.CronTasks {
		if err := r.reconcileTask(task); err != nil {
			return err
		}
	}
	return nil
}

func (r *CronTasksCountSpecEnforcer) reconcileTask(task postgresV1.KubegresCronTask) error {
	desired := r.newCronJob(task)
	current := &batch.CronJob{}
	key := client.ObjectKey{Namespace: desired.Namespace, Name: desired.Name}
	if err := r.kubegresContext.Client.Get(r.kubegresContext.Ctx, key, current); err != nil {
		if apierrors.IsNotFound(err) {
			return r.kubegresContext.Client.Create(r.kubegresContext.Ctx, desired)
		}
		return err
	}
	if !r.isManagedCronTask(current) {
		return fmt.Errorf("CronJob %q already exists but is not managed by this Kubegres cron task", current.Name)
	}
	storageChanged, err := reconcileTaskStorage(&current.Spec.JobTemplate.Spec.Template.Spec, &desired.Spec.JobTemplate.Spec.Template.Spec, task.Script)
	if err != nil {
		return fmt.Errorf("CronJob %q: %w", current.Name, err)
	}
	if !reconcileOwnedCronTaskFields(current, desired) && !storageChanged {
		return nil
	}
	return r.kubegresContext.Client.Update(r.kubegresContext.Ctx, current)
}

// reconcileOwnedCronTaskFields copies only fields whose ownership is explicit
// in the cron-task configuration. The live object is the update payload, so
// defaults and unrelated controller/user changes survive optimistic updates.
func reconcileOwnedCronTaskFields(current, desired *batch.CronJob) bool {
	changed := false
	set := func(dst *string, src string) {
		if *dst != src {
			*dst = src
			changed = true
		}
	}
	set(&current.Spec.Schedule, desired.Spec.Schedule)
	if desired.Spec.ConcurrencyPolicy != "" {
		setPolicy := batch.ConcurrencyPolicy(desired.Spec.ConcurrencyPolicy)
		if current.Spec.ConcurrencyPolicy != setPolicy {
			current.Spec.ConcurrencyPolicy = setPolicy
			changed = true
		}
	} else if current.Spec.ConcurrencyPolicy != "" && current.Spec.ConcurrencyPolicy != batch.AllowConcurrent {
		current.Spec.ConcurrencyPolicy = batch.AllowConcurrent
		changed = true
	}
	if desired.Spec.SuccessfulJobsHistoryLimit != nil {
		if current.Spec.SuccessfulJobsHistoryLimit == nil || *current.Spec.SuccessfulJobsHistoryLimit != *desired.Spec.SuccessfulJobsHistoryLimit {
			current.Spec.SuccessfulJobsHistoryLimit = desired.Spec.SuccessfulJobsHistoryLimit
			changed = true
		}
	} else if current.Spec.SuccessfulJobsHistoryLimit != nil && *current.Spec.SuccessfulJobsHistoryLimit != 3 {
		current.Spec.SuccessfulJobsHistoryLimit = nil
		changed = true
	}
	if desired.Spec.FailedJobsHistoryLimit != nil {
		if current.Spec.FailedJobsHistoryLimit == nil || *current.Spec.FailedJobsHistoryLimit != *desired.Spec.FailedJobsHistoryLimit {
			current.Spec.FailedJobsHistoryLimit = desired.Spec.FailedJobsHistoryLimit
			changed = true
		}
	} else if current.Spec.FailedJobsHistoryLimit != nil && *current.Spec.FailedJobsHistoryLimit != 1 {
		current.Spec.FailedJobsHistoryLimit = nil
		changed = true
	}
	if desired.Spec.TimeZone != nil {
		if current.Spec.TimeZone == nil || *current.Spec.TimeZone != *desired.Spec.TimeZone {
			current.Spec.TimeZone = desired.Spec.TimeZone
			changed = true
		}
	} else if current.Spec.TimeZone != nil {
		current.Spec.TimeZone = nil
		changed = true
	}
	var desiredContainer *core.Container
	for i := range desired.Spec.JobTemplate.Spec.Template.Spec.Containers {
		if desired.Spec.JobTemplate.Spec.Template.Spec.Containers[i].Name == cronTaskContainerName {
			desiredContainer = &desired.Spec.JobTemplate.Spec.Template.Spec.Containers[i]
			break
		}
	}
	for i := range current.Spec.JobTemplate.Spec.Template.Spec.Containers {
		container := &current.Spec.JobTemplate.Spec.Template.Spec.Containers[i]
		if container.Name != cronTaskContainerName || desiredContainer == nil {
			continue
		}
		if container.Image != desiredContainer.Image {
			container.Image = desiredContainer.Image
			changed = true
		}
		if !slices.Equal(container.Command, desiredContainer.Command) {
			container.Command = append([]string(nil), desiredContainer.Command...)
			changed = true
		}
		if !slices.Equal(container.Args, desiredContainer.Args) {
			container.Args = append([]string(nil), desiredContainer.Args...)
			changed = true
		}
	}
	return changed
}

// Mount paths are unique per container, but a volume can serve multiple paths.
// Validate sources before attaching anything. On conflict the caller discards
// the local object, including any earlier changes in this reconcile.
func reconcileTaskStorage(pod, desired *core.PodSpec, script *postgresV1.KubegresCronTaskScript) (bool, error) {
	idx := slices.IndexFunc(pod.Containers, func(c core.Container) bool { return c.Name == cronTaskContainerName })
	if idx < 0 {
		return false, fmt.Errorf("missing task container %q", cronTaskContainerName)
	}
	task := &pod.Containers[idx]
	changed := false
	configured := map[string]bool{}
	for _, want := range desired.Volumes {
		if configured[want.Name] {
			return false, fmt.Errorf("duplicate task volume %q", want.Name)
		}
		configured[want.Name] = true
		i := slices.IndexFunc(pod.Volumes, func(v core.Volume) bool { return v.Name == want.Name })
		if i < 0 {
			pod.Volumes = append(pod.Volumes, *want.DeepCopy())
			changed = true
			continue
		}
		live := &pod.Volumes[i]
		if sameTaskVolumeSource(live.VolumeSource, want.VolumeSource) {
			continue
		}
		// Only a generated script mount at its configured path can authorize
		// rotating the ConfigMap. The reserved name alone is not ownership.
		if script == nil || want.Name != cronTaskScriptVolume || live.ConfigMap == nil || !exclusiveScriptMount(pod, task, script.MountPath) {
			return false, fmt.Errorf("incompatible or shared task volume %q", want.Name)
		}
		rotated := live.DeepCopy()
		rotated.ConfigMap.Name = script.ConfigMapName
		if !sameTaskVolumeSource(rotated.VolumeSource, want.VolumeSource) {
			return false, fmt.Errorf("incompatible script source %q", want.Name)
		}
		live.ConfigMap.Name = script.ConfigMapName
		changed = true
	}
	// newCronJob builds exactly one desired container.
	for _, want := range desired.Containers[0].VolumeMounts {
		if !configured[want.Name] {
			return false, fmt.Errorf("task mount %q has no configured volume", want.MountPath)
		}
		i := slices.IndexFunc(task.VolumeMounts, func(m core.VolumeMount) bool { return m.MountPath == want.MountPath })
		if i < 0 {
			task.VolumeMounts = append(task.VolumeMounts, *want.DeepCopy())
			changed = true
			continue
		}
		live := &task.VolumeMounts[i]
		if live.Name != want.Name {
			return false, fmt.Errorf("task mount path %q is occupied", want.MountPath)
		}
		if script != nil && want.Name == cronTaskScriptVolume && want.MountPath == script.MountPath && live.SubPath != want.SubPath {
			if live.SubPath == "" || live.SubPathExpr != "" {
				return false, fmt.Errorf("script mount path %q is occupied", want.MountPath)
			}
			live.SubPath = want.SubPath
			changed = true
		}
	}
	return changed, nil
}

func exclusiveScriptMount(pod *core.PodSpec, task *core.Container, path string) bool {
	found := false
	for _, containers := range [][]core.Container{pod.Containers, pod.InitContainers} {
		for i := range containers {
			for _, m := range containers[i].VolumeMounts {
				if m.Name != cronTaskScriptVolume {
					continue
				}
				if &containers[i] != task || m.MountPath != path || m.SubPath == "" || m.SubPathExpr != "" {
					return false
				}
				found = true
			}
		}
	}
	for _, c := range pod.EphemeralContainers {
		for _, m := range c.VolumeMounts {
			if m.Name == cronTaskScriptVolume {
				return false
			}
		}
	}
	return found
}

func sameTaskVolumeSource(a, b core.VolumeSource) bool {
	if equality.Semantic.DeepEqual(a, b) {
		return true
	}
	// Compare defaulted copies: never write defaults back to either object.
	normalize := func(source core.VolumeSource) *core.VolumeSource {
		v := source.DeepCopy()
		mode := int32(0644)
		switch {
		case v.ConfigMap != nil && v.ConfigMap.DefaultMode == nil:
			v.ConfigMap.DefaultMode = &mode
		case v.Secret != nil && v.Secret.DefaultMode == nil:
			v.Secret.DefaultMode = &mode
		case v.Projected != nil:
			if v.Projected.DefaultMode == nil {
				v.Projected.DefaultMode = &mode
			}
			for _, projection := range v.Projected.Sources {
				if token := projection.ServiceAccountToken; token != nil && token.ExpirationSeconds == nil {
					seconds := int64(3600)
					token.ExpirationSeconds = &seconds
				}
				if projection.DownwardAPI != nil {
					defaultTaskFieldRefs(projection.DownwardAPI.Items)
				}
			}
		case v.DownwardAPI != nil:
			if v.DownwardAPI.DefaultMode == nil {
				v.DownwardAPI.DefaultMode = &mode
			}
			defaultTaskFieldRefs(v.DownwardAPI.Items)
		}
		return v
	}
	return equality.Semantic.DeepEqual(normalize(a), normalize(b))
}

func defaultTaskFieldRefs(items []core.DownwardAPIVolumeFile) {
	for _, item := range items {
		if ref := item.FieldRef; ref != nil && ref.APIVersion == "" {
			ref.APIVersion = "v1"
		}
	}
}

func (r *CronTasksCountSpecEnforcer) newCronJob(task postgresV1.KubegresCronTask) *batch.CronJob {
	postgres := r.kubegresContext.Kubegres
	container := core.Container{
		Name:         cronTaskContainerName,
		Image:        task.Image,
		Command:      task.Command,
		Args:         task.Args,
		Env:          mergedEnv(postgres.Spec.Env, task.Env),
		VolumeMounts: append([]core.VolumeMount{}, task.VolumeMounts...),
	}
	podSpec := core.PodSpec{
		RestartPolicy:    core.RestartPolicyOnFailure,
		Containers:       []core.Container{container},
		Volumes:          append([]core.Volume{}, task.Volumes...),
		ImagePullSecrets: append([]core.LocalObjectReference{}, postgres.Spec.ImagePullSecrets...),
	}
	if task.Script != nil {
		podSpec.Volumes = append(podSpec.Volumes, core.Volume{
			Name: cronTaskScriptVolume,
			VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{
				LocalObjectReference: core.LocalObjectReference{Name: task.Script.ConfigMapName},
			}},
		})
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, core.VolumeMount{
			Name: cronTaskScriptVolume, MountPath: task.Script.MountPath, SubPath: task.Script.Key,
		})
	}

	cronJob := &batch.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cronTaskName(postgres.Name, task.Name),
			Namespace:   postgres.Namespace,
			Annotations: customAnnotations(postgres.Annotations),
			Labels: map[string]string{
				cronTaskManagedByLabel: "true",
				cronTaskNameLabel:      task.Name,
				cronTaskOwnerLabel:     postgres.Name,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(postgres, postgresV1.GroupVersion.WithKind(ctx.KindKubegres))},
		},
		Spec: batch.CronJobSpec{
			Schedule: task.Schedule,
			JobTemplate: batch.JobTemplateSpec{Spec: batch.JobSpec{Template: core.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Annotations: customAnnotations(postgres.Annotations)},
				Spec:       podSpec,
			}}},
		},
	}
	if task.ConcurrencyPolicy != "" {
		cronJob.Spec.ConcurrencyPolicy = batch.ConcurrencyPolicy(task.ConcurrencyPolicy)
	}
	cronJob.Spec.SuccessfulJobsHistoryLimit = task.SuccessfulJobsHistoryLimit
	cronJob.Spec.FailedJobsHistoryLimit = task.FailedJobsHistoryLimit
	cronJob.Spec.TimeZone = task.TimeZone
	return cronJob
}

func (r *CronTasksCountSpecEnforcer) isManagedCronTask(cronJob *batch.CronJob) bool {
	if cronJob.Labels[cronTaskManagedByLabel] != "true" {
		return false
	}
	for _, owner := range cronJob.OwnerReferences {
		if owner.UID == r.kubegresContext.Kubegres.UID && owner.Controller != nil && *owner.Controller {
			return true
		}
	}
	return false
}

func cronTaskName(kubegresName, taskName string) string {
	name := fmt.Sprintf("%s-task-%s", kubegresName, taskName)
	if len(name) <= 63 {
		return name
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))[:8]
	return name[:54] + "-" + digest
}

func mergedEnv(inherited, local []core.EnvVar) []core.EnvVar {
	localNames := make(map[string]struct{}, len(local))
	for _, env := range local {
		localNames[env.Name] = struct{}{}
	}
	merged := make([]core.EnvVar, 0, len(inherited)+len(local))
	for _, env := range inherited {
		if _, overridden := localNames[env.Name]; !overridden {
			merged = append(merged, env)
		}
	}
	return append(merged, local...)
}

func customAnnotations(annotations map[string]string) map[string]string {
	result := make(map[string]string, len(annotations))
	for key, value := range annotations {
		if key != "kubectl.kubernetes.io/last-applied-configuration" {
			result[key] = value
		}
	}
	return result
}
