/*
Copyright 2026.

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
	"strings"
	"testing"
)

// validateWatchdogSafety warnings (new fields only; existing validation is
// never tightened).
func TestWatchdogSafetyWarnings(t *testing.T) {
	validator := &StorageBasedRemediationConfigValidator{}
	ctx := context.Background()

	newConfig := func(mutate func(*StorageBasedRemediationConfig)) *StorageBasedRemediationConfig {
		config := &StorageBasedRemediationConfig{
			Spec: StorageBasedRemediationConfigSpec{},
		}
		mutate(config)
		return config
	}

	t.Run("AllowNowayout warns on create", func(t *testing.T) {
		config := newConfig(func(c *StorageBasedRemediationConfig) {
			policy := WatchdogNowayoutPolicyAllowNowayout
			c.Spec.WatchdogNowayoutPolicy = &policy
		})
		warnings, err := validator.ValidateCreate(ctx, config)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "watchdogNowayoutPolicy=AllowNowayout") {
			t.Errorf("expected the AllowNowayout warning, got %v", warnings)
		}
	})

	t.Run("Disarmed warns on update", func(t *testing.T) {
		oldConfig := newConfig(func(*StorageBasedRemediationConfig) {})
		config := newConfig(func(c *StorageBasedRemediationConfig) {
			mode := WatchdogModeDisarmed
			c.Spec.WatchdogMode = &mode
		})
		warnings, err := validator.ValidateUpdate(ctx, oldConfig, config)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "watchdogMode=Disarmed") {
			t.Errorf("expected the Disarmed warning, got %v", warnings)
		}
	})

	t.Run("default posture warns about nothing", func(t *testing.T) {
		config := newConfig(func(*StorageBasedRemediationConfig) {})
		warnings, err := validator.ValidateCreate(ctx, config)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(warnings) != 0 {
			t.Errorf("expected no warnings, got %v", warnings)
		}
	})

	t.Run("Refuse is a hardening posture and does not warn", func(t *testing.T) {
		config := newConfig(func(c *StorageBasedRemediationConfig) {
			policy := WatchdogNowayoutPolicyRefuse
			c.Spec.WatchdogNowayoutPolicy = &policy
			block := WatchdogDisarmPolicyBlock
			c.Spec.WatchdogDisarmPolicy = &block
		})
		warnings, err := validator.ValidateCreate(ctx, config)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(warnings) != 0 {
			t.Errorf("expected no warnings, got %v", warnings)
		}
	})
}

// Get* accessors normalize absent (and garbage) values to today's
// behavior: absent = current behavior is the compatibility contract.
func TestWatchdogFieldAccessors(t *testing.T) {
	spec := &StorageBasedRemediationConfigSpec{}

	if spec.GetWatchdogMode() != WatchdogModeArmed {
		t.Error("absent mode must default to Armed")
	}
	if spec.GetWatchdogNowayoutPolicy() != WatchdogNowayoutPolicyWarnAndArm {
		t.Error("absent policy must default to WarnAndArm")
	}
	if spec.GetWatchdogDisarmPolicy() != WatchdogDisarmPolicyBlock {
		t.Error("absent disarm policy must default to Block")
	}

	garbageMode := WatchdogModeType("banana")
	spec.WatchdogMode = &garbageMode
	garbagePolicy := WatchdogNowayoutPolicyType("banana")
	spec.WatchdogNowayoutPolicy = &garbagePolicy
	garbageDisarm := WatchdogDisarmPolicyType("banana")
	spec.WatchdogDisarmPolicy = &garbageDisarm
	if spec.GetWatchdogMode() != WatchdogModeArmed ||
		spec.GetWatchdogNowayoutPolicy() != WatchdogNowayoutPolicyWarnAndArm ||
		spec.GetWatchdogDisarmPolicy() != WatchdogDisarmPolicyBlock {
		t.Error("garbage values must normalize to today's behavior (never wider)")
	}

	disarmed := WatchdogModeDisarmed
	spec.WatchdogMode = &disarmed
	refuse := WatchdogNowayoutPolicyRefuse
	spec.WatchdogNowayoutPolicy = &refuse
	allow := WatchdogDisarmPolicyAllowWithWarning
	spec.WatchdogDisarmPolicy = &allow
	if spec.GetWatchdogMode() != WatchdogModeDisarmed ||
		spec.GetWatchdogNowayoutPolicy() != WatchdogNowayoutPolicyRefuse ||
		spec.GetWatchdogDisarmPolicy() != WatchdogDisarmPolicyAllowWithWarning {
		t.Error("explicit values must round-trip")
	}
}
