/*
Copyright 2023 Reactive Tech Limited.
"Reactive Tech Limited" is a company located in England, United Kingdom.
https://www.reactive-tech.io

Lead Developer: Alex Arica

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resources_count_spec

import (
	"fmt"
	"regexp"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"reactive-tech.io/kubegres/internal/controller/spec/template"
	states2 "reactive-tech.io/kubegres/internal/controller/states"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type BackUpCronJobCountSpecEnforcer struct {
	kubegresContext  ctx.KubegresContext
	resourcesStates  states2.ResourcesStates
	resourcesCreator template.ResourcesCreatorFromTemplate
}

func CreateBackUpCronJobCountSpecEnforcer(kubegresContext ctx.KubegresContext,
	resourcesStates states2.ResourcesStates,
	resourcesCreator template.ResourcesCreatorFromTemplate) BackUpCronJobCountSpecEnforcer {

	return BackUpCronJobCountSpecEnforcer{
		kubegresContext:  kubegresContext,
		resourcesStates:  resourcesStates,
		resourcesCreator: resourcesCreator,
	}
}

func (r *BackUpCronJobCountSpecEnforcer) EnforceSpec() error {

	if r.isCronJobDeployed() {

		hasSpecChanged, err := r.hasSpecChanged()
		if err != nil {
			r.kubegresContext.Log.ErrorEvent("BackUpCronJobSpecCheckErr", err, "Unable to check whether the BackUp CronJob spec has changed.")
			return err
		}
		if !hasSpecChanged {
			return r.reconcileBackupSourceHost()
		}
	}

	if !r.isBackUpConfigured() {
		if r.isCronJobDeployed() {
			return r.deleteCronJob()
		}
		return nil
	}

	configMapNameForBackUp := r.getConfigMapNameForBackUp(r.resourcesStates.Config)
	useEphemeralVolume, err := r.shouldUseEphemeralVolume()
	if err != nil {
		return err
	}
	cronJob, err := r.resourcesCreator.CreateBackUpCronJob(configMapNameForBackUp, useEphemeralVolume)
	if err != nil {
		r.kubegresContext.Log.ErrorEvent("BackUpCronJobTemplateErr", err, "Unable to create a BackUp CronJob object from template.")
		return err
	}

	// Keep the current CronJob if the requested replacement cannot be rendered.
	if r.isCronJobDeployed() {
		if err := r.deleteCronJob(); err != nil {
			return err
		}
	}
	return r.deployCronJob(cronJob)
}

// Change the template for future Jobs without replacing the CronJob or its Jobs.
func (r *BackUpCronJobCountSpecEnforcer) reconcileBackupSourceHost() error {
	current := r.resourcesStates.BackUp.DeployedCronJob
	if !metav1.IsControlledBy(current, r.kubegresContext.Kubegres) {
		return nil
	}
	env := current.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env
	desired, err := r.resourcesCreator.DesiredBackupEnv()
	if err != nil {
		return err
	}
	want, err := reconcileBackupEnv(env, desired)
	if err != nil {
		return fmt.Errorf("backup CronJob %s host placement conflict: %w", current.Name, err)
	}
	if equality.Semantic.DeepEqual(env, want) {
		return nil
	}
	updated := current.DeepCopy()
	updated.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env = want
	patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})
	if err := r.kubegresContext.Client.Patch(r.kubegresContext.Ctx, updated, patch); err != nil {
		return fmt.Errorf("update backup CronJob source host: %w", err)
	}
	return nil
}

// A gap is the number of non-host entries before a host. Only host entries
// can be written; all other entries are positional anchors, never desired values.
func reconcileBackupEnv(env, desired []core.EnvVar) ([]core.EnvVar, error) {
	const host = ctx.EnvVarNameBackupSourceHost
	var other []core.EnvVar
	var oldGaps []int
	positions := map[string][]int{}
	for _, v := range env {
		if v.Name == host {
			oldGaps = append(oldGaps, len(other))
			continue
		}
		positions[v.Name] = append(positions[v.Name], len(other))
		other = append(other, v)
	}
	total := map[string]int{}
	for _, v := range desired {
		if v.Name != host {
			total[v.Name]++
		}
	}
	before := map[string]int{}
	var hosts []core.EnvVar
	var gaps []int
	for _, v := range desired {
		if v.Name != host {
			before[v.Name]++
			continue
		}
		lo, hi, err := hostGapBounds(v, len(other), positions, total, before)
		if err != nil {
			return nil, err
		}
		index := len(hosts)
		if index > 0 {
			lo = max(lo, gaps[index-1])
		}
		gap := -1
		switch {
		case index < len(oldGaps) && lo <= oldGaps[index] && oldGaps[index] <= hi:
			gap = oldGaps[index] // Keep externally interleaved env in its existing order.
		case lo == hi:
			gap = lo
		default:
			return nil, fmt.Errorf("no unambiguous gap for host declaration %d", index)
		}
		if v.ValueFrom != nil && v.ValueFrom.FieldRef != nil && v.ValueFrom.FieldRef.APIVersion == "" {
			v = *v.DeepCopy()
			v.ValueFrom.FieldRef.APIVersion = "v1"
		}
		hosts = append(hosts, v)
		gaps = append(gaps, gap)
	}
	result := make([]core.EnvVar, 0, len(other)+len(hosts))
	start := 0
	for i, gap := range gaps {
		result = append(result, other[start:gap]...)
		result = append(result, hosts[i])
		start = gap
	}
	return append(result, other[start:]...), nil
}

// Kubelet treats $$ as an escaped dollar; it is not a dependency on the
// variable named by a following parenthesized string.
var envExpansion = regexp.MustCompile(`\$\$|\$\(([^)]*)\)`)

func hostGapBounds(host core.EnvVar, size int, positions map[string][]int, total, before map[string]int) (lo, hi int, err error) {
	for _, ref := range envExpansion.FindAllStringSubmatch(host.Value, -1) {
		name := ref[1]
		if before[name] > 0 && len(positions[name]) == 0 {
			return 0, 0, fmt.Errorf("missing expansion anchor %q", name)
		}
	}
	hi = size
	for name, count := range total {
		ps := positions[name]
		if len(ps) == 0 {
			continue
		} // Missing unrelated names are not ours to restore.
		left, right := before[name], count-before[name]
		if left > 0 && right > 0 && len(ps) < count {
			return 0, 0, fmt.Errorf("missing occurrences of anchor %q", name)
		}
		// A valid gap leaves the required occurrences on their respective sides.
		// Extra deployed duplicates can make several gaps valid; prefer the old
		// gap in that case rather than identifying anchors by their values.
		if left > 0 {
			lo = max(lo, ps[min(left, len(ps))-1]+1)
		}
		if right > 0 {
			hi = min(hi, ps[len(ps)-min(right, len(ps))])
		}
	}
	return lo, hi, nil
}

// shouldUseEphemeralVolume keeps an existing configured PVC as the durable
// backup destination, while allowing a backup to provision temporary storage
// when the PVC is omitted or has not been created yet. Generic ephemeral
// volumes are owned by the Pod and are cleaned up with it.
func (r *BackUpCronJobCountSpecEnforcer) shouldUseEphemeralVolume() (bool, error) {
	pvcName := r.kubegresContext.Kubegres.Spec.Backup.PvcName
	if pvcName == "" {
		return true, nil
	}

	pvc := &core.PersistentVolumeClaim{}
	err := r.kubegresContext.Client.Get(r.kubegresContext.Ctx,
		types.NamespacedName{Namespace: r.kubegresContext.Kubegres.Namespace, Name: pvcName}, pvc)
	if err == nil {
		return false, nil
	}
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

func (r *BackUpCronJobCountSpecEnforcer) getConfigMapNameForBackUp(configStates states2.ConfigStates) string {
	if configStates.ConfigLocations.BackUpScript == ctx.BaseConfigMapVolumeName {
		return configStates.BaseConfigName
	}
	return configStates.CustomConfigName
}

func (r *BackUpCronJobCountSpecEnforcer) deployCronJob(cronJob batch.CronJob) error {

	r.kubegresContext.Log.Info("Deploying BackUp CronJob.", "CronJob name", cronJob.Name)

	if err := r.kubegresContext.Client.Create(r.kubegresContext.Ctx, &cronJob); err != nil {
		r.kubegresContext.Log.ErrorEvent("BackUpCronJobDeploymentErr", err, "Unable to deploy BackUp CronJob.", "CronJob name", cronJob.Name)
		return err
	}

	r.kubegresContext.Log.InfoEvent("BackUpCronJobDeployment", "Deployed BackUp CronJob.", "CronJob name", cronJob.Name)
	return nil
}

func (r *BackUpCronJobCountSpecEnforcer) isBackUpConfigured() bool {
	return r.kubegresContext.Kubegres.Spec.Backup.Schedule != ""
}

func (r *BackUpCronJobCountSpecEnforcer) isCronJobDeployed() bool {
	return r.resourcesStates.BackUp.IsCronJobDeployed
}

func (r *BackUpCronJobCountSpecEnforcer) hasSpecChanged() (hasSpecChanged bool, err error) {

	cronJob := r.resourcesStates.BackUp.DeployedCronJob
	cronJobSpec := &cronJob.Spec
	cronJobTemplateSpec := cronJob.Spec.JobTemplate.Spec.Template.Spec
	kubegresBackUpSpec := r.kubegresContext.Kubegres.Spec.Backup

	currentSchedule := cronJobSpec.Schedule
	expectedSchedule := kubegresBackUpSpec.Schedule
	if currentSchedule != expectedSchedule {
		hasSpecChanged = true
		r.logSpecChange("spec.backup.schedule")
	}

	currentVolumeMount := cronJobTemplateSpec.Containers[0].VolumeMounts[0].MountPath
	expectedVolumeMount := kubegresBackUpSpec.VolumeMount
	if currentVolumeMount != expectedVolumeMount {
		hasSpecChanged = true
		r.logSpecChange("spec.backup.volumeMount")
	}

	currentPvcName := ""
	currentUsesEphemeral := cronJobTemplateSpec.Volumes[0].Ephemeral != nil
	if cronJobTemplateSpec.Volumes[0].PersistentVolumeClaim != nil {
		currentPvcName = cronJobTemplateSpec.Volumes[0].PersistentVolumeClaim.ClaimName
	}
	expectedPvcName := kubegresBackUpSpec.PvcName
	expectedUsesEphemeral := expectedPvcName == ""
	if expectedPvcName != "" {
		expectedUsesEphemeral, err = r.shouldUseEphemeralVolume()
		if err != nil {
			return false, err
		}
	}
	if expectedUsesEphemeral {
		// The CronJob falls back to an ephemeral volume while the configured
		// PVC does not exist, so it is expected to reference no PVC.
		expectedPvcName = ""
	}
	if currentPvcName != expectedPvcName || currentUsesEphemeral != expectedUsesEphemeral {
		hasSpecChanged = true
		r.logSpecChange("spec.backup.pvcName")
	}
	if expectedUsesEphemeral && kubegresBackUpSpec.Size != "" {
		if currentUsesEphemeral && cronJobTemplateSpec.Volumes[0].Ephemeral.VolumeClaimTemplate != nil {
			currentRequest, hasStorageRequest := cronJobTemplateSpec.Volumes[0].Ephemeral.VolumeClaimTemplate.Spec.Resources.Requests[core.ResourceStorage]
			expectedRequest, parseErr := resource.ParseQuantity(kubegresBackUpSpec.Size)
			if !hasStorageRequest || parseErr != nil || currentRequest.Cmp(expectedRequest) != 0 {
				hasSpecChanged = true
				r.logSpecChange("spec.backup.size")
			}
		} else {
			hasSpecChanged = true
			r.logSpecChange("spec.backup.size")
		}
	}

	currentImage := cronJobTemplateSpec.Containers[0].Image
	expectedImage := kubegresBackUpSpec.Image
	if expectedImage == "" {
		expectedImage = r.kubegresContext.Kubegres.Spec.Image
	}
	if currentImage != expectedImage {
		hasSpecChanged = true
		r.logSpecChange("spec.backup.image")
	}

	currentCustomConfig := cronJobTemplateSpec.Volumes[1].ConfigMap.Name
	expectedCustomConfig := r.getConfigMapNameForBackUp(r.resourcesStates.Config)
	if currentCustomConfig != expectedCustomConfig {
		hasSpecChanged = true
		r.logSpecChange("spec.backup.customConfig")
	}

	currentTimeZone := ""
	if cronJobSpec.TimeZone != nil {
		currentTimeZone = *cronJobSpec.TimeZone
	}
	expectedTimeZone := ""
	if kubegresBackUpSpec.TimeZone != nil {
		expectedTimeZone = *kubegresBackUpSpec.TimeZone
	}
	if currentTimeZone != expectedTimeZone {
		hasSpecChanged = true
		r.logSpecChange("spec.backup.timeZone")
	}

	return hasSpecChanged, nil
}

func (r *BackUpCronJobCountSpecEnforcer) deleteCronJob() error {

	err := r.kubegresContext.Client.Delete(r.kubegresContext.Ctx, r.resourcesStates.BackUp.DeployedCronJob)
	if err != nil {
		r.kubegresContext.Log.ErrorEvent("PodSpecEnforcementErr", err,
			"Unable to delete a Backup CronJob which had its spec changed. "+
				"The aim of the deletion is to trigger a re-creation of the CronJob.",
			"CronJob name:", r.resourcesStates.BackUp.DeployedCronJob.Name)
		return err
	}

	r.kubegresContext.Log.InfoEvent("BackUpCronJobDeletion", "Deleted BackUp CronJob.", "CronJob name", r.resourcesStates.BackUp.DeployedCronJob.Name)
	return nil
}

func (r *BackUpCronJobCountSpecEnforcer) logSpecChange(specName string) {
	r.kubegresContext.Log.Info("BackUp spec '"+specName+"' has changed. "+
		"We will delete Backup CronJob resource so that it gets re-created by Kubegres "+
		"and the spec change will be applied on creation.",
		"CronJob name:", r.resourcesStates.BackUp.DeployedCronJob.Name)
}
