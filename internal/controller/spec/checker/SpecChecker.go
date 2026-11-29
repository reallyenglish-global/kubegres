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

package checker

import (
	"errors"
	"fmt"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	postgresV1 "reactive-tech.io/kubegres/api/v1"
	"reactive-tech.io/kubegres/internal/controller/ctx"
	"reactive-tech.io/kubegres/internal/controller/states"
	"reactive-tech.io/kubegres/internal/controller/states/statefulset"
	"reflect"
)

type SpecChecker struct {
	kubegresContext ctx.KubegresContext
	resourcesStates states.ResourcesStates
}

type SpecCheckResult struct {
	HasSpecFatalError bool
	FatalErrorMessage string
}

func CreateSpecChecker(kubegresContext ctx.KubegresContext, resourcesStates states.ResourcesStates) SpecChecker {
	return SpecChecker{kubegresContext: kubegresContext, resourcesStates: resourcesStates}
}

func (r *SpecChecker) CheckSpec() (SpecCheckResult, error) {

	specCheckResult := SpecCheckResult{}

	spec := &r.kubegresContext.Kubegres.Spec
	if errMsg := r.bootstrapSpecError(spec); errMsg != "" {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg(errMsg)
		return specCheckResult, nil
	}
	if errMsg := r.validateCronTasks(spec.CronTasks); errMsg != "" {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg(errMsg)
		return specCheckResult, nil
	}
	primaryStatefulSet := r.getPrimaryStatefulSet()
	primaryStatefulSetSpec := primaryStatefulSet.StatefulSet.Spec
	const emptyStr = ""

	if primaryStatefulSet.Pod.IsReady {

		primaryVolumeMount := primaryStatefulSetSpec.Template.Spec.Containers[0].VolumeMounts[0].MountPath
		if spec.Database.VolumeMount != primaryVolumeMount {

			specCheckResult.HasSpecFatalError = true
			requestedMount := spec.Database.VolumeMount
			if err := r.rollbackDatabaseField("spec.database.volumeMount", func(spec *postgresV1.KubegresSpec) {
				spec.Database.VolumeMount = primaryVolumeMount
			}); err != nil {
				return specCheckResult, err
			}
			specCheckResult.FatalErrorMessage = r.createErrMsgSpecCannotBeChanged("spec.database.volumeMount",
				primaryVolumeMount, requestedMount,
				"Otherwise, the cluster of PostgreSql servers risk of being inconsistent.")
		}

		primaryStorageClassName := primaryStatefulSetSpec.VolumeClaimTemplates[0].Spec.StorageClassName
		if *spec.Database.StorageClassName != *primaryStorageClassName {

			specCheckResult.HasSpecFatalError = true
			requestedClass := *spec.Database.StorageClassName
			if err := r.rollbackDatabaseField("spec.database.storageClassName", func(spec *postgresV1.KubegresSpec) {
				spec.Database.StorageClassName = primaryStorageClassName
			}); err != nil {
				return specCheckResult, err
			}
			specCheckResult.FatalErrorMessage = r.createErrMsgSpecCannotBeChanged("spec.database.storageClassName",
				*primaryStorageClassName, requestedClass,
				"Otherwise, the cluster of PostgreSql servers risk of being inconsistent.")
		}

		primaryStorageSizeQuantity := primaryStatefulSetSpec.VolumeClaimTemplates[0].Spec.Resources.Requests[v1.ResourceStorage]
		primaryStorageSize := primaryStorageSizeQuantity.String()
		desiredStorageSize, parseErr := resource.ParseQuantity(spec.Database.Size)
		if parseErr != nil {
			specCheckResult.HasSpecFatalError = true
			specCheckResult.FatalErrorMessage = r.logSpecErrMsg("The value of 'spec.database.size' is not a valid Kubernetes storage quantity: " + parseErr.Error())
		} else if spec.Database.Size != primaryStorageSize && desiredStorageSize.Cmp(primaryStorageSizeQuantity) < 0 {
			specCheckResult.HasSpecFatalError = true
			requestedSize := spec.Database.Size
			if err := r.rollbackDatabaseField("spec.database.size", func(spec *postgresV1.KubegresSpec) {
				spec.Database.Size = primaryStorageSize
			}); err != nil {
				return specCheckResult, err
			}
			specCheckResult.FatalErrorMessage = r.createErrMsgSpecCannotBeChanged("spec.database.size",
				primaryStorageSize, requestedSize,
				"Persistent volumes can only be expanded, never shrunk.")
		} else if spec.Database.Size != primaryStorageSize && !r.doesStorageClassAllowVolumeExpansion() {

			specCheckResult.HasSpecFatalError = true
			requestedSize := spec.Database.Size
			if err := r.rollbackDatabaseField("spec.database.size", func(spec *postgresV1.KubegresSpec) {
				spec.Database.Size = primaryStorageSize
			}); err != nil {
				return specCheckResult, err
			}
			specCheckResult.FatalErrorMessage = r.createErrMsgSpecCannotBeChanged("spec.database.size",
				primaryStorageSize, requestedSize,
				"The StorageClass does not allow volume expansion. The option AllowVolumeExpansion is set to false.")

			// TODO: condition to remove when Kubernetes allows updating storage size in StatefulSet (see https://github.com/kubernetes/enhancements/pull/2842)
			// PVC expansion is handled by StorageClassSizeSpecEnforcer. Do not
			// mutate the StatefulSet's immutable volumeClaimTemplate here.
		}

		if r.hasCustomVolumeClaimTemplatesChanged(primaryStatefulSetSpec) {
			specCheckResult.HasSpecFatalError = true
			specCheckResult.FatalErrorMessage = r.logSpecErrMsg("In the Resources Spec, the array 'spec.Volume.VolumeClaimTemplates' " +
				"has changed. Kubernetes does not allow to update that field in StatefulSet specification. Please rollback your changes in the YAML.")
		}

		if specCheckResult.HasSpecFatalError {
			return specCheckResult, nil
		}
	}

	if !r.dbStorageClassDeployed() {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg("In the Resources Spec the value of " +
			"'spec.database.storageClassName' has a StorageClass name which is not deployed. Please deploy this StorageClass, " +
			"otherwise this operator cannot work correctly.")
	}

	if spec.Database.Size == emptyStr {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.createErrMsgSpecUndefined("spec.database.size")
	}

	if r.isCustomConfigNotDeployed(spec) {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg("In the Resources Spec the value of " +
			"'spec.customConfig' has a configMap name which is not deployed. Please deploy this configMap otherwise this " +
			"operator cannot work correctly.")
	}

	if !r.doesEnvVarExist(ctx.EnvVarNameOfPostgresSuperUserPsw) {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.createErrMsgSpecUndefined("spec.env.POSTGRES_PASSWORD")
	}

	if !r.doesEnvVarExist(ctx.EnvVarNameOfPostgresReplicationUserPsw) {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.createErrMsgSpecUndefined("spec.env.POSTGRES_REPLICATION_PASSWORD")
	}

	if *spec.Replicas <= 0 {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.createErrMsgSpecUndefined("spec.replicas")
	}

	if spec.Image == "" {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.createErrMsgSpecUndefined("spec.image")
	}

	if errMsg := r.backupSpecError(spec); errMsg != "" {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg(errMsg)
	}

	reservedVolumeName := r.doCustomVolumeClaimTemplatesHaveReservedName()
	if reservedVolumeName != "" {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg("In the Resources Spec the value of " +
			"'spec.Volume.VolumeClaimTemplates' has an entry with a volume name which is a reserved name: " + reservedVolumeName + " . " +
			"That name cannot be used and it is reserved for Kubegres internal usages. Please change that name in the YAML.")
	}

	reservedVolumeName = r.doCustomVolumesHaveReservedName()
	if reservedVolumeName != "" {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg("In the Resources Spec the value of " +
			"'spec.Volume.Volumes' has an entry with a volume name which is a reserved name: " + reservedVolumeName + " . " +
			"That name cannot be used and it is reserved for Kubegres internal usages. Please change that name in the YAML.")
	}

	reservedVolumeName = r.doCustomVolumeMountsHaveReservedName()
	if reservedVolumeName != "" {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg("In the Resources Spec the value of " +
			"'spec.Volume.VolumeMounts' has an entry with a volume name which is a reserved name: " + reservedVolumeName + " . " +
			"That name cannot be used and it is reserved for Kubegres internal usages. Please change that name in the YAML.")
	}

	if r.doCustomVolumeMountsHaveReservedPath() {
		specCheckResult.HasSpecFatalError = true
		specCheckResult.FatalErrorMessage = r.logSpecErrMsg("In the Resources Spec the value of 'spec.Volume.VolumeMounts' " +
			"has an entry with a 'mountPath' value which is reserved for the Postgres database: " + r.kubegresContext.Kubegres.Spec.Database.VolumeMount + " . " +
			"That value cannot be used and it is reserved for Kubegres internal usages. Please change that value in the YAML.")
	}

	return specCheckResult, nil
}

func (r *SpecChecker) rollbackDatabaseField(field string, correct func(*postgresV1.KubegresSpec)) error {
	current := r.kubegresContext.Kubegres
	corrected := current.DeepCopy()
	correct(&corrected.Spec)
	// Keep the observed resourceVersion so a concurrent user edit causes a
	// conflict. The next reconcile recomputes the correction from a new read.
	if err := r.kubegresContext.Client.Update(r.kubegresContext.Ctx, corrected); err != nil {
		return fmt.Errorf("persist rollback of %s: %w", field, err)
	}
	*current = *corrected
	return nil
}

// Backup storage error messages are exported so integration tests can assert
// the exact event text without duplicating it.
const (
	ErrMsgBackupStorageUndefined = "In the Resources Spec a backup schedule is set but neither 'spec.Backup.PvcName' nor 'spec.Backup.Size' is defined. " +
		"Set 'spec.Backup.PvcName' to use an existing PersistentVolumeClaim or 'spec.Backup.Size' to use temporary storage."
	ErrMsgBackupPvcNotDeployed = "In the Resources Spec the value of 'spec.Backup.PvcName' has a PersistentVolumeClaim name which is not deployed. " +
		"Please deploy this PersistentVolumeClaim or set 'spec.Backup.Size' to use temporary storage, otherwise this operator cannot work correctly."
)

// backupSpecError validates a scheduled backup. Storage may be an existing
// PVC (spec.Backup.PvcName) or a generic ephemeral PVC (spec.Backup.Size); when
// a named PVC is not deployed, Size is used to provision the temporary claim.
func (r *SpecChecker) backupSpecError(spec *postgresV1.KubegresSpec) string {
	if !r.isBackUpConfigured(spec) {
		return ""
	}
	const emptyStr = ""
	if spec.Backup.VolumeMount == emptyStr {
		return "In the Resources Spec the value of 'spec.Backup.VolumeMount' is undefined. Please set a value otherwise this operator cannot work correctly."
	}
	if spec.Backup.PvcName == emptyStr && spec.Backup.Size == emptyStr {
		return ErrMsgBackupStorageUndefined
	}
	if spec.Backup.PvcName != emptyStr && !r.isBackUpPvcDeployed() && spec.Backup.Size == emptyStr {
		return ErrMsgBackupPvcNotDeployed
	}
	return ""
}

func (r *SpecChecker) isBackUpConfigured(spec *postgresV1.KubegresSpec) bool {
	return spec.Backup.Schedule != ""
}

func (r *SpecChecker) validateCronTasks(tasks []postgresV1.KubegresCronTask) string {
	seen := make(map[string]struct{}, len(tasks))
	for index, task := range tasks {
		field := fmt.Sprintf("spec.cronTasks[%d]", index)
		if task.Name == "" || task.Schedule == "" || task.Image == "" {
			return field + " must define name, schedule, and image."
		}
		if reasons := validation.IsDNS1123Label(task.Name); len(reasons) > 0 {
			return field + ".name must be a DNS-1123 label."
		}
		if _, duplicate := seen[task.Name]; duplicate {
			return "spec.cronTasks has duplicate task name '" + task.Name + "'."
		}
		seen[task.Name] = struct{}{}
		if task.ConcurrencyPolicy != "" && task.ConcurrencyPolicy != "Allow" && task.ConcurrencyPolicy != "Forbid" && task.ConcurrencyPolicy != "Replace" {
			return field + ".concurrencyPolicy must be Allow, Forbid, or Replace."
		}
		if task.Script != nil && (task.Script.ConfigMapName == "" || task.Script.Key == "" || task.Script.MountPath == "") {
			return field + ".script must define configMapName, key, and mountPath."
		}
	}
	return ""
}

func (r *SpecChecker) dbStorageClassDeployed() bool {
	return r.resourcesStates.DbStorageClass.IsDeployed
}

func (r *SpecChecker) isBackUpPvcDeployed() bool {
	return r.resourcesStates.BackUp.IsPvcDeployed
}

func (r *SpecChecker) isCustomConfigNotDeployed(spec *postgresV1.KubegresSpec) bool {
	return spec.CustomConfig != "" &&
		spec.CustomConfig != ctx.BaseConfigMapName &&
		!r.resourcesStates.Config.IsCustomConfigDeployed
}

func (r *SpecChecker) createErrMsgSpecUndefined(specName string) string {
	errorMsg := "In the Resources Spec the value of '" + specName + "' is undefined. Please set a value otherwise this operator cannot work correctly."
	return r.logSpecErrMsg(errorMsg)
}

func (r *SpecChecker) createErrMsgSpecCannotBeChanged(specName, currentValue, newValue, reason string) string {
	errorMsg := "In the Resources Spec the value of '" + specName + "' cannot be changed from '" + currentValue + "' to '" + newValue + "' after Pods were created. " +
		reason + " " +
		"We roll-backed Kubegres spec to the currently working value '" + currentValue + "'. " +
		"If you know what you are doing, you can manually update that spec in every StatefulSet of your PostgreSql cluster and then Kubegres will automatically update itself."
	return r.logSpecErrMsg(errorMsg)
}

func (r *SpecChecker) logSpecErrMsg(errorMsg string) string {
	r.kubegresContext.Log.ErrorEvent("SpecCheckErr", errors.New(errorMsg), "")
	return errorMsg
}

func (r *SpecChecker) doesEnvVarExist(envName string) bool {
	for _, envVar := range r.kubegresContext.Kubegres.Spec.Env {
		if envVar.Name == envName {
			return true
		}
	}
	return false
}

func (r *SpecChecker) getPrimaryStatefulSet() statefulset.StatefulSetWrapper {
	return r.resourcesStates.StatefulSets.Primary
}

func (r *SpecChecker) doesStorageClassAllowVolumeExpansion() bool {
	storageClass, err := r.resourcesStates.DbStorageClass.GetStorageClass()
	if err != nil {
		return false
	}
	return storageClass.AllowVolumeExpansion != nil && *storageClass.AllowVolumeExpansion
}

func (r *SpecChecker) doCustomVolumeClaimTemplatesHaveReservedName() string {
	for _, customVolumeClaimTemplate := range r.kubegresContext.Kubegres.Spec.Volume.VolumeClaimTemplates {
		if r.kubegresContext.IsReservedVolumeName(customVolumeClaimTemplate.Name) {
			return customVolumeClaimTemplate.Name
		}
	}
	return ""
}

func (r *SpecChecker) doCustomVolumesHaveReservedName() string {
	for _, customVolume := range r.kubegresContext.Kubegres.Spec.Volume.Volumes {
		if r.kubegresContext.IsReservedVolumeName(customVolume.Name) {
			return customVolume.Name
		}
	}
	return ""
}

func (r *SpecChecker) doCustomVolumeMountsHaveReservedName() string {
	for _, customVolumeMount := range r.kubegresContext.Kubegres.Spec.Volume.VolumeMounts {
		if r.kubegresContext.IsReservedVolumeName(customVolumeMount.Name) {
			return customVolumeMount.Name
		}
	}
	return ""
}

func (r *SpecChecker) doCustomVolumeMountsHaveReservedPath() bool {
	for _, customVolumeMount := range r.kubegresContext.Kubegres.Spec.Volume.VolumeMounts {
		if customVolumeMount.MountPath == r.kubegresContext.Kubegres.Spec.Database.VolumeMount {
			return true
		}
	}
	return false
}

func (r *SpecChecker) hasCustomVolumeClaimTemplatesChanged(primaryStatefulSetSpec apps.StatefulSetSpec) bool {

	customVolumeClaimTemplatesCount := 0
	for _, currentVolumeClaimTemplate := range primaryStatefulSetSpec.VolumeClaimTemplates {

		if !r.kubegresContext.IsReservedVolumeName(currentVolumeClaimTemplate.Name) {
			customVolumeClaimTemplatesCount++
			if !r.doesCurrentVolumeClaimTemplateExistInExpectedSpec(currentVolumeClaimTemplate) {
				return true
			}
		}
	}

	if customVolumeClaimTemplatesCount != len(r.kubegresContext.Kubegres.Spec.Volume.VolumeClaimTemplates) {
		return true
	}

	return false
}

func (r *SpecChecker) doesCurrentVolumeClaimTemplateExistInExpectedSpec(currentCustomVolumeClaimTemplate v1.PersistentVolumeClaim) bool {

	for _, expectedCustomVolumeClaimTemplate := range r.kubegresContext.Kubegres.Spec.Volume.VolumeClaimTemplates {

		if expectedCustomVolumeClaimTemplate.Name == currentCustomVolumeClaimTemplate.Name &&
			reflect.DeepEqual(expectedCustomVolumeClaimTemplate.Spec.StorageClassName, currentCustomVolumeClaimTemplate.Spec.StorageClassName) &&
			reflect.DeepEqual(expectedCustomVolumeClaimTemplate.Spec.Resources, currentCustomVolumeClaimTemplate.Spec.Resources) {
			return true
		}
	}
	return false
}
