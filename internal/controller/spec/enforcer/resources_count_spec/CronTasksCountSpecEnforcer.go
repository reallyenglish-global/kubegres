package resources_count_spec

import (
	"crypto/sha256"
	"fmt"
	"slices"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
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
	if !reconcileOwnedCronTaskFields(current, desired) {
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
	var desiredScriptVolume *core.Volume
	var desiredScriptMount *core.VolumeMount
	for i := range desired.Spec.JobTemplate.Spec.Template.Spec.Volumes {
		volume := &desired.Spec.JobTemplate.Spec.Template.Spec.Volumes[i]
		if volume.Name == cronTaskScriptVolume && volume.ConfigMap != nil {
			desiredScriptVolume = volume
			break
		}
	}
	// Install explicitly configured task volumes only when their names are
	// unoccupied. Existing same-name volumes may be user/API-owned and are not
	// safe to overwrite based on name alone.
	podSpec := &current.Spec.JobTemplate.Spec.Template.Spec
	desiredPodSpec := &desired.Spec.JobTemplate.Spec.Template.Spec
	for i := range desiredPodSpec.Volumes {
		wanted := &desiredPodSpec.Volumes[i]
		if wanted.Name == cronTaskScriptVolume && desiredScriptVolume != nil {
			continue
		}
		found := false
		for j := range podSpec.Volumes {
			if podSpec.Volumes[j].Name == wanted.Name {
				found = true
				break
			}
		}
		if !found {
			podSpec.Volumes = append(podSpec.Volumes, *wanted.DeepCopy())
			changed = true
		}
	}
	if desiredScriptVolume != nil {
		found := false
		for i := range podSpec.Volumes {
			volume := &podSpec.Volumes[i]
			if volume.Name != cronTaskScriptVolume {
				continue
			}
			found = true
			if volume.ConfigMap != nil && volume.ConfigMap.Name != desiredScriptVolume.ConfigMap.Name {
				volume.ConfigMap.Name = desiredScriptVolume.ConfigMap.Name
				changed = true
			}
		}
		if !found {
			podSpec.Volumes = append(podSpec.Volumes, *desiredScriptVolume.DeepCopy())
			changed = true
		}
		for i := range desired.Spec.JobTemplate.Spec.Template.Spec.Containers {
			container := &desired.Spec.JobTemplate.Spec.Template.Spec.Containers[i]
			if container.Name == cronTaskContainerName {
				for j := range container.VolumeMounts {
					if container.VolumeMounts[j].Name == cronTaskScriptVolume {
						desiredScriptMount = &container.VolumeMounts[j]
						break
					}
				}
				break
			}
		}
		if desiredScriptMount != nil {
			for i := range podSpec.Containers {
				container := &podSpec.Containers[i]
				if container.Name != cronTaskContainerName {
					continue
				}
				mountFound := false
				for j := range container.VolumeMounts {
					mount := &container.VolumeMounts[j]
					if mount.MountPath != desiredScriptMount.MountPath {
						continue
					}
					mountFound = true
					if mount.Name == cronTaskScriptVolume && mount.SubPath != desiredScriptMount.SubPath {
						mount.SubPath = desiredScriptMount.SubPath
						changed = true
					}
				}
				if !mountFound {
					collision := false
					for j := range container.VolumeMounts {
						if container.VolumeMounts[j].Name == desiredScriptMount.Name || container.VolumeMounts[j].MountPath == desiredScriptMount.MountPath {
							collision = true
							break
						}
					}
					if !collision {
						container.VolumeMounts = append(container.VolumeMounts, *desiredScriptMount.DeepCopy())
						changed = true
					}
				}
			}
		}
	}
	// Install explicit mounts only when both the path and name are free. Same
	// volume names at different paths are valid and remain untouched.
	for i := range desiredPodSpec.Containers {
		wantedContainer := &desiredPodSpec.Containers[i]
		if wantedContainer.Name != cronTaskContainerName {
			continue
		}
		for j := range wantedContainer.VolumeMounts {
			wanted := &wantedContainer.VolumeMounts[j]
			if wanted.Name == cronTaskScriptVolume && desiredScriptMount != nil {
				continue
			}
			for k := range podSpec.Containers {
				container := &podSpec.Containers[k]
				if container.Name != cronTaskContainerName {
					continue
				}
				foundName, foundPath := false, false
				for m := range container.VolumeMounts {
					mount := &container.VolumeMounts[m]
					foundName = foundName || mount.Name == wanted.Name
					foundPath = foundPath || mount.MountPath == wanted.MountPath
				}
				if !foundName && !foundPath {
					container.VolumeMounts = append(container.VolumeMounts, *wanted.DeepCopy())
					changed = true
				}
			}
		}
	}
	return changed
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
