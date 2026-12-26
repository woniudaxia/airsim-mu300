package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func policyConfig(v [4]int) string {
	return fmt.Sprintf("AUTO=%d\nSTOP_C=%d\nRESUME_C=%d\nRETRY_S=%d\n", v[0], v[1], v[2], v[3])
}

// Only consume the exact schema produced by savePowerPolicy, never shell code.
func (a *deviceAdmin) savedPolicy() ([4]int, bool) {
	b, err := limitedFile(a.path(powerPolicyConf), 128)
	if err != nil {
		return [4]int{}, false
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 4 {
		return [4]int{}, false
	}
	for i, line := range lines {
		_, lines[i], _ = strings.Cut(line, "=")
	}
	v, ok := parsePowerPolicy(strings.Join(lines, " "))
	return v, ok && policyConfig(v) == string(b)
}

func (a *deviceAdmin) restorePowerPolicy() bool {
	lock, err := updateFileLock(a.data, "power-policy.lock")
	if err != nil {
		return false
	}
	defer lock.Close()
	v, ok := a.savedPolicy()
	// Missing or malformed preferences never arm auto.
	if !ok {
		return true
	}
	current, valid := parsePowerPolicy(a.text(powerPolicyNode))
	return valid && (current == v || a.writePolicyNode(v) == nil)
}

func (a *deviceAdmin) autoEligible() bool {
	return a.autoCommand() != ""
}

func (a *deviceAdmin) autoCommand() string {
	v, ok := a.savedPolicy()
	current, valid := parsePowerPolicy(a.text(powerPolicyNode))
	if !ok || !valid || v[0] != 1 || current != v || !a.policyDriver() {
		return ""
	}
	s := a.powerStatus()
	if s["supported"] != true || s["state"] != "off" {
		return ""
	}
	temp, known := s["temp_decic"].(int64)
	if !known || temp < 150 || temp >= int64(v[1])*10 {
		return ""
	}
	resumed := temp <= int64(v[2])*10
	state := s["auto_state"]
	if state == "dcp_ready" || (state == "dcp_cooling" && resumed) {
		return "auto_dcp\n"
	}
	if s["fixed_online"] == true && s["contract_ua"] == int64(3000000) &&
		(state == "ready" || (state == "cooling" && resumed)) {
		return "auto\n"
	}
	return ""
}

// The driver does its own 250 ms monitoring. This process can only request a
// fresh start on a fixed contract or driver-reported DCP candidate. Never retry an uncertain write
// in the same tick. No AT reads while disconnected, paused or already active.
func (a *deviceAdmin) monitorPower(ctx context.Context) {
	if kernelConfigDigest(a.path("/proc/config.gz")) != verifiedAudioConfig {
		return
	}
	restored := false
	for ctx.Err() == nil {
		delay := 10 * time.Second
		if a.powerSupport() == "" && a.policyDriver() {
			if !restored {
				restored = a.restorePowerPolicy()
			}
			if v, ok := a.savedPolicy(); restored && ok && v[0] == 1 {
				delay = time.Duration(v[3]) * time.Second
				if a.autoEligible() {
					_ = a.startPower(ctx, true)
				}
			}
		} else {
			restored = false
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
