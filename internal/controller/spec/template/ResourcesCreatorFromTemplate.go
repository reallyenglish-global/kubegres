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

package template

import (
	"fmt"
	"strconv"

	"reactive-tech.io/kubegres/internal/controller/ctx"

	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	postgresV1 "reactive-tech.io/kubegres/api/v1"
)

type ResourcesCreatorFromTemplate struct {
	kubegresContext        ctx.KubegresContext
	customConfigSpecHelper CustomConfigSpecHelper
	templateFromFiles      ResourceTemplateLoader
}

const (
	KubegresInternalAnnotationKey = "kubectl.kubernetes.io/last-applied-configuration"
)

func CreateResourcesCreatorFromTemplate(kubegresContext ctx.KubegresContext,
	customConfigSpecHelper CustomConfigSpecHelper,
	resourceTemplateLoader ResourceTemplateLoader) ResourcesCreatorFromTemplate {

	return ResourcesCreatorFromTemplate{
		kubegresContext:        kubegresContext,
		customConfigSpecHelper: customConfigSpecHelper,
		templateFromFiles:      resourceTemplateLoader,
	}
}

func (r *ResourcesCreatorFromTemplate) CreateBaseConfigMap() (core.ConfigMap, error) {

	baseConfigMap, err := r.templateFromFiles.LoadBaseConfigMap()
	if err != nil {
		return core.ConfigMap{}, err
	}

	baseConfigMap.Namespace = r.kubegresContext.Kubegres.Namespace
	//baseConfigMap.OwnerReferences = r.getOwnerReference()

	return baseConfigMap, nil
}

func (r *ResourcesCreatorFromTemplate) CreatePrimaryService() (core.Service, error) {

	primaryService, err := r.templateFromFiles.LoadPrimaryService()
	if err != nil {
		return core.Service{}, err
	}

	r.initService(&primaryService)

	primaryService.Name = r.kubegresContext.GetServiceResourceName(true)

	return primaryService, nil
}

func (r *ResourcesCreatorFromTemplate) CreateReplicaService() (core.Service, error) {

	replicaService, err := r.templateFromFiles.LoadReplicaService()
	if err != nil {
		return core.Service{}, err
	}

	r.initService(&replicaService)

	replicaService.Name = r.kubegresContext.GetServiceResourceName(false)

	return replicaService, nil
}

func (r *ResourcesCreatorFromTemplate) CreatePrimaryStatefulSet(statefulSetInstanceIndex int32) (apps.StatefulSet, error) {

	statefulSetTemplate, err := r.templateFromFiles.LoadPrimaryStatefulSet()
	if err != nil {
		return apps.StatefulSet{}, err
	}

	primaryServiceName := r.kubegresContext.GetServiceResourceName(true)
	r.initStatefulSet(primaryServiceName, &statefulSetTemplate, statefulSetInstanceIndex)
	primaryPVCName := fmt.Sprintf("%s-%s-0", ctx.DatabaseVolumeName, statefulSetTemplate.Name)
	if err := configureLogicalBootstrap(r.kubegresContext.Kubegres, &statefulSetTemplate.Spec.Template.Spec, primaryPVCName); err != nil {
		return apps.StatefulSet{}, err
	}
	r.customConfigSpecHelper.ConfigureStatefulSet(&statefulSetTemplate)
	r.configureArchive(&statefulSetTemplate)
	return statefulSetTemplate, nil
}

func (r *ResourcesCreatorFromTemplate) CreateReplicaStatefulSet(statefulSetInstanceIndex int32) (apps.StatefulSet, error) {

	statefulSetTemplate, err := r.templateFromFiles.LoadReplicaStatefulSet()
	if err != nil {
		return apps.StatefulSet{}, err
	}

	primaryServiceName := r.kubegresContext.GetServiceResourceName(true)
	replicaServiceName := r.kubegresContext.GetServiceResourceName(false)

	r.initStatefulSet(replicaServiceName, &statefulSetTemplate, statefulSetInstanceIndex)
	r.customConfigSpecHelper.ConfigureStatefulSet(&statefulSetTemplate)
	r.configureArchive(&statefulSetTemplate)

	initContainer := &statefulSetTemplate.Spec.Template.Spec.InitContainers[0]
	postgresSpec := r.kubegresContext.Kubegres.Spec
	initContainer.Image = postgresSpec.Image
	initContainer.Env[0].Value = primaryServiceName
	initContainer.Env[1].ValueFrom = r.getEnvVar(ctx.EnvVarNameOfPostgresReplicationUserPsw).ValueFrom
	initContainer.Env[2].Value = postgresSpec.Database.VolumeMount + "/" + ctx.DefaultDatabaseFolder
	initContainer.VolumeMounts[0].MountPath = postgresSpec.Database.VolumeMount

	return statefulSetTemplate, nil
}

func (r *ResourcesCreatorFromTemplate) CreateBackUpCronJob(configMapNameForBackUp string, useEphemeralVolume bool) (batch.CronJob, error) {

	backUpCronJob, err := r.templateFromFiles.LoadBackUpCronJob()
	if err != nil {
		return batch.CronJob{}, err
	}

	postgres := r.kubegresContext.Kubegres
	backupSpec := postgres.Spec.Backup
	backUpName := ctx.CronJobNamePrefix + postgres.Name

	backUpCronJob.Name = backUpName
	backUpCronJob.Namespace = postgres.Namespace
	backUpCronJob.OwnerReferences = r.getOwnerReference()

	backUpCronJob.Spec.Schedule = backupSpec.Schedule
	backUpCronJob.Spec.TimeZone = backupSpec.TimeZone

	backUpCronJob.Spec.JobTemplate.Spec.Template.Annotations = r.getCustomAnnotations()

	backUpCronJobSpec := &backUpCronJob.Spec.JobTemplate.Spec.Template.Spec

	if useEphemeralVolume {
		if backupSpec.Size == "" {
			return batch.CronJob{}, fmt.Errorf("spec.backup.size is required when the backup PVC is not available")
		}
		storageSize, err := resource.ParseQuantity(backupSpec.Size)
		if err != nil {
			return batch.CronJob{}, fmt.Errorf("invalid spec.backup.size %q: %w", backupSpec.Size, err)
		}
		if storageSize.Sign() <= 0 {
			return batch.CronJob{}, fmt.Errorf("invalid spec.backup.size %q: must be greater than zero", backupSpec.Size)
		}
		backUpCronJobSpec.Volumes[0].PersistentVolumeClaim = nil
		backUpCronJobSpec.Volumes[0].Ephemeral = &core.EphemeralVolumeSource{
			VolumeClaimTemplate: &core.PersistentVolumeClaimTemplate{
				Spec: core.PersistentVolumeClaimSpec{
					AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
					Resources:   core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: storageSize}},
				},
			},
		}
		// Delete the completed Job and Pod promptly so the generic ephemeral PVC
		// is also released after the backup attempt finishes.
		ttlSecondsAfterFinished := int32(0)
		backUpCronJob.Spec.JobTemplate.Spec.TTLSecondsAfterFinished = &ttlSecondsAfterFinished
	} else {
		backUpCronJobSpec.Volumes[0].PersistentVolumeClaim.ClaimName = backupSpec.PvcName
	}
	backUpCronJobSpec.Volumes[1].ConfigMap.Name = configMapNameForBackUp

	backUpCronJobContainer := &backUpCronJobSpec.Containers[0]
	backUpCronJobContainer.Image = postgres.Spec.Image
	if backupSpec.Image != "" {
		backUpCronJobContainer.Image = backupSpec.Image
	}
	backUpCronJobContainer.VolumeMounts[0].MountPath = backupSpec.VolumeMount
	backUpCronJobContainer.Env = r.backupEnv(backUpCronJobContainer.Env)
	return backUpCronJob, nil
}

// DesiredBackupEnv renders the same ordered environment as creation, without
// consulting storage or other unrelated CronJob configuration.
func (r *ResourcesCreatorFromTemplate) DesiredBackupEnv() ([]core.EnvVar, error) {
	job, err := r.templateFromFiles.LoadBackUpCronJob()
	if err != nil {
		return nil, err
	}
	return r.backupEnv(job.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env), nil
}

func (r *ResourcesCreatorFromTemplate) backupEnv(env []core.EnvVar) []core.EnvVar {
	pg := r.kubegresContext.Kubegres
	env[0].ValueFrom = r.getEnvVar(ctx.EnvVarNameOfPostgresSuperUserPsw).ValueFrom
	env[1].Value = pg.Name
	env[2].Value = pg.Spec.Backup.VolumeMount
	env[3].Value = r.kubegresContext.GetBackupSourceHostName()
	return append(env, pg.Spec.Env...)
}

func (r *ResourcesCreatorFromTemplate) initService(service *core.Service) {

	resourceName := r.kubegresContext.Kubegres.Name
	service.Namespace = r.kubegresContext.Kubegres.Namespace
	service.OwnerReferences = r.getOwnerReference()
	service.Labels["app"] = resourceName
	service.Spec.Selector["app"] = resourceName
	service.Spec.Ports[0].Port = r.kubegresContext.Kubegres.Spec.Port
}

func (r *ResourcesCreatorFromTemplate) initStatefulSet(
	serviceName string,
	statefulSetTemplate *apps.StatefulSet,
	statefulSetInstanceIndex int32) {

	instanceIndex := strconv.Itoa(int(statefulSetInstanceIndex))
	resourceName := r.kubegresContext.Kubegres.Name
	statefulSetResourceName := r.kubegresContext.GetStatefulSetResourceName(statefulSetInstanceIndex)
	postgresSpec := r.kubegresContext.Kubegres.Spec

	statefulSetTemplate.Name = statefulSetResourceName
	statefulSetTemplate.Namespace = r.kubegresContext.Kubegres.Namespace
	statefulSetTemplate.Annotations = r.getCustomAnnotations()
	statefulSetTemplate.Labels["app"] = resourceName
	statefulSetTemplate.Labels["index"] = instanceIndex
	statefulSetTemplate.OwnerReferences = r.getOwnerReference()

	statefulSetTemplate.Spec.ServiceName = serviceName
	statefulSetTemplate.Spec.Selector.MatchLabels["app"] = resourceName
	statefulSetTemplate.Spec.Selector.MatchLabels["index"] = instanceIndex
	statefulSetTemplate.Spec.Template.Labels["app"] = resourceName
	statefulSetTemplate.Spec.Template.Labels["index"] = instanceIndex
	statefulSetTemplate.Spec.Template.Annotations = r.getCustomAnnotations()

	statefulSetTemplateSpec := &statefulSetTemplate.Spec.Template.Spec

	if postgresSpec.TerminationGracePeriodSeconds != nil {
		statefulSetTemplateSpec.TerminationGracePeriodSeconds = postgresSpec.TerminationGracePeriodSeconds
	}

	if postgresSpec.ImagePullSecrets != nil {
		statefulSetTemplateSpec.ImagePullSecrets = append(statefulSetTemplateSpec.ImagePullSecrets, postgresSpec.ImagePullSecrets...)
	}

	container := &statefulSetTemplateSpec.Containers[0]
	container.Name = statefulSetResourceName
	container.Image = postgresSpec.Image
	container.Ports[0].ContainerPort = postgresSpec.Port
	container.VolumeMounts[0].MountPath = postgresSpec.Database.VolumeMount
	container.Env = append(container.Env, core.EnvVar{Name: ctx.EnvVarNamePgData, Value: postgresSpec.Database.VolumeMount + "/" + ctx.DefaultDatabaseFolder})
	container.Env = append(container.Env, r.kubegresContext.Kubegres.Spec.Env...)

	statefulSetTemplate.Spec.VolumeClaimTemplates[0].Spec.StorageClassName = postgresSpec.Database.StorageClassName
	statefulSetTemplate.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests = core.ResourceList{core.ResourceStorage: resource.MustParse(postgresSpec.Database.Size)}

	if postgresSpec.Scheduler.Affinity != nil {
		statefulSetTemplateSpec.Affinity = postgresSpec.Scheduler.Affinity
	}

	if len(postgresSpec.Scheduler.Tolerations) > 0 {
		statefulSetTemplateSpec.Tolerations = postgresSpec.Scheduler.Tolerations
	}
	resources := postgresSpec.Resources
	if statefulSetTemplate.Labels["replicationRole"] == "primary" {
		resources = postgresSpec.ResourcesForPrimary()
	} else if statefulSetTemplate.Labels["replicationRole"] == "replica" {
		resources = postgresSpec.ResourcesForReplica()
	}
	if resources.Requests != nil || resources.Limits != nil {
		statefulSetTemplate.Spec.Template.Spec.Containers[0].Resources = resources
	}

	if postgresSpec.Volume.VolumeClaimTemplates != nil {

		for _, volumeClaimTemplate := range postgresSpec.Volume.VolumeClaimTemplates {
			persistentVolumeClaim := core.PersistentVolumeClaim{}
			persistentVolumeClaim.Name = volumeClaimTemplate.Name
			persistentVolumeClaim.Namespace = r.kubegresContext.Kubegres.Namespace
			persistentVolumeClaim.Spec = volumeClaimTemplate.Spec
			statefulSetTemplate.Spec.VolumeClaimTemplates = append(statefulSetTemplate.Spec.VolumeClaimTemplates, persistentVolumeClaim)
		}
	}

	if postgresSpec.Volume.Volumes != nil {
		statefulSetTemplate.Spec.Template.Spec.Volumes = append(statefulSetTemplate.Spec.Template.Spec.Volumes, r.kubegresContext.Kubegres.Spec.Volume.Volumes...)
	}

	if postgresSpec.Volume.VolumeMounts != nil {
		statefulSetTemplate.Spec.Template.Spec.Containers[0].VolumeMounts = append(statefulSetTemplate.Spec.Template.Spec.Containers[0].VolumeMounts, r.kubegresContext.Kubegres.Spec.Volume.VolumeMounts...)
	}

	if postgresSpec.ContainerSecurityContext != nil {
		statefulSetTemplate.Spec.Template.Spec.Containers[0].SecurityContext = postgresSpec.ContainerSecurityContext

		if len(statefulSetTemplate.Spec.Template.Spec.InitContainers) > 0 {
			statefulSetTemplate.Spec.Template.Spec.InitContainers[0].SecurityContext = postgresSpec.ContainerSecurityContext
		}
	}

	if postgresSpec.SecurityContext != nil {
		statefulSetTemplate.Spec.Template.Spec.SecurityContext = postgresSpec.SecurityContext
	}

	if postgresSpec.Probe.LivenessProbe != nil {
		statefulSetTemplate.Spec.Template.Spec.Containers[0].LivenessProbe = postgresSpec.Probe.LivenessProbe
	}

	if postgresSpec.Probe.ReadinessProbe != nil {
		statefulSetTemplate.Spec.Template.Spec.Containers[0].ReadinessProbe = postgresSpec.Probe.ReadinessProbe
	}

	if postgresSpec.ServiceAccountName != "" {
		statefulSetTemplate.Spec.Template.Spec.ServiceAccountName = postgresSpec.ServiceAccountName
	}
}

func (r *ResourcesCreatorFromTemplate) configureArchive(statefulSet *apps.StatefulSet) {
	backupSpec := r.kubegresContext.Kubegres.Spec.Backup
	container := &statefulSet.Spec.Template.Spec.Containers[0]
	if backupSpec.ArchiveCommand != "" {
		container.Args = append(container.Args,
			"-c", "archive_mode=on",
			"-c", "archive_command="+backupSpec.ArchiveCommand,
		)
	}
	if backupSpec.RestoreCommand != "" {
		container.Args = append(container.Args, "-c", "restore_command="+backupSpec.RestoreCommand)
	}
}

// Extract annotations set in Kubegres YAML by
// excluding the internal annotation "kubectl.kubernetes.io/last-applied-configuration"
func (r *ResourcesCreatorFromTemplate) getCustomAnnotations() map[string]string {

	var customSpecAnnotations = make(map[string]string)

	for key, value := range r.kubegresContext.Kubegres.ObjectMeta.Annotations {
		if key == KubegresInternalAnnotationKey {
			continue
		}
		customSpecAnnotations[key] = value
	}

	return customSpecAnnotations
}

func (r *ResourcesCreatorFromTemplate) getOwnerReference() []metav1.OwnerReference {
	return []metav1.OwnerReference{*metav1.NewControllerRef(r.kubegresContext.Kubegres, postgresV1.GroupVersion.WithKind(ctx.KindKubegres))}
}

func (r *ResourcesCreatorFromTemplate) getEnvVar(envName string) core.EnvVar {
	for _, envVar := range r.kubegresContext.Kubegres.Spec.Env {
		if envVar.Name == envName {
			return envVar
		}
	}
	return core.EnvVar{}
}

func (r *ResourcesCreatorFromTemplate) doesCustomConfigExist() bool {
	return r.kubegresContext.Kubegres.Spec.CustomConfig != "" &&
		r.kubegresContext.Kubegres.Spec.CustomConfig != ctx.BaseConfigMapName
}
