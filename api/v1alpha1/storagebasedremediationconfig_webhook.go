/*
Copyright 2025.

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

package v1alpha1

import (
	"context"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// log is for logging in this package.
var sbrConfigLog = logf.Log.WithName("sbrconfig-resource")

// +kubebuilder:webhook:path=/validate-storage-based-remediation-medik8s-io-v1alpha1-storagebasedremediationconfig,mutating=false,failurePolicy=fail,sideEffects=None,groups=storage-based-remediation.medik8s.io,resources=storagebasedremediationconfigs,verbs=create;update,versions=v1alpha1,name=vstoragebasedremediationconfig.kb.io,admissionReviewVersions=v1

// StorageBasedRemediationConfigValidator implements admission webhook validation for StorageBasedRemediationConfig
type StorageBasedRemediationConfigValidator struct{}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (v *StorageBasedRemediationConfigValidator) ValidateCreate(ctx context.Context, sbrConfig *StorageBasedRemediationConfig) (admission.Warnings, error) {
	sbrConfigLog.Info("validate create", "name", sbrConfig.Name, "namespace", sbrConfig.Namespace)

	// Validate the StorageBasedRemediationConfig spec
	if err := sbrConfig.Spec.ValidateAll(); err != nil {
		return nil, fmt.Errorf("StorageBasedRemediationConfig spec validation failed: %w", err)
	}

	// TODO: Add node selector overlap validation once we can access the client
	// For now, the validation logic is in the controller
	sbrConfigLog.V(1).Info("Admission webhook validation passed", "name", sbrConfig.Name)

	return validateWatchdogSafety(sbrConfig), nil
}

// validateWatchdogSafety validates ONLY the new watchdog-safety fields and
// returns their admission warnings. Per the design's compatibility
// contract, webhook rules cover only the new fields; existing fields'
// validation is never tightened.
//
// The fields themselves are enum-constrained by the CRD schema; this
// function adds the human-facing Warning when a field requests a dangerous
// posture (an admission Warning is the only enforceable acknowledgement -
// the CSV and docs spell out the consequences).
func validateWatchdogSafety(sbrConfig *StorageBasedRemediationConfig) admission.Warnings {
	var warnings admission.Warnings

	if policy := sbrConfig.Spec.WatchdogNowayoutPolicy; policy != nil &&
		*policy == WatchdogNowayoutPolicyAllowNowayout {
		warnings = append(warnings,
			"watchdogNowayoutPolicy=AllowNowayout opts in to arming nowayout watchdogs. "+
				"An armed nowayout device can never be stopped - not by the magic close, not by killing the agent: "+
				"the node reboots unconditionally when the timeout expires if nothing pets it, and a disarm request "+
				"puts it in nowayout-hold (petting forever, fencing suppressed). "+
				"Only set AllowNowayout on nodes whose unconditional-reboot semantics you accept.")
	}

	if mode := sbrConfig.Spec.WatchdogMode; mode != nil && *mode == WatchdogModeDisarmed {
		warnings = append(warnings,
			"watchdogMode=Disarmed puts every agent into maintenance mode: detection and reporting stay on, "+
				"but ALL self-initiated fencing (watchdog stop-petting and forced reboot) is suppressed until "+
				"the mode is set back to Armed. Remediation CRs are deferred while disarmed; pause Node Healthcheck "+
				"when disarming, and alert on a disarm active for more than 24h.")
	}

	return warnings
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (v *StorageBasedRemediationConfigValidator) ValidateUpdate(
	ctx context.Context,
	oldSbrConfig, sbrConfig *StorageBasedRemediationConfig,
) (admission.Warnings, error) {
	sbrConfigLog.Info("validate update", "name", sbrConfig.Name, "namespace", sbrConfig.Namespace)

	// Validate the StorageBasedRemediationConfig spec
	if err := sbrConfig.Spec.ValidateAll(); err != nil {
		return nil, fmt.Errorf("StorageBasedRemediationConfig spec validation failed: %w", err)
	}

	// SharedStorageVolumeMode is immutable after creation.
	// nil resolves to Filesystem for comparison: nil→Filesystem is allowed, nil→Block is rejected.
	oldMode := oldSbrConfig.Spec.GetSharedStorageVolumeMode()
	newMode := sbrConfig.Spec.GetSharedStorageVolumeMode()
	if oldMode != newMode {
		return nil, fmt.Errorf("sharedStorageVolumeMode is immutable: cannot change from %q to %q", oldMode, newMode)
	}

	// TODO: Add node selector overlap validation once we can access the client
	// For now, the validation logic is in the controller
	sbrConfigLog.V(1).Info("Admission webhook validation passed", "name", sbrConfig.Name)

	return validateWatchdogSafety(sbrConfig), nil
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (v *StorageBasedRemediationConfigValidator) ValidateDelete(ctx context.Context, sbrConfig *StorageBasedRemediationConfig) (admission.Warnings, error) {
	sbrConfigLog.Info("validate delete", "name", sbrConfig.Name, "namespace", sbrConfig.Namespace)

	// No validation needed for deletion
	return nil, nil
}

// SetupWithManager sets up the webhook with the Manager.
func (v *StorageBasedRemediationConfigValidator) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &StorageBasedRemediationConfig{}).
		WithValidator(v).
		Complete()
}
