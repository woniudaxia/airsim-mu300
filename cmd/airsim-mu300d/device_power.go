package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	powerNode       = "/sys/class/power_supply/bq2560x_charger/device/u30air_3a"
	powerAutoNode   = "/sys/class/power_supply/bq2560x_charger/device/u30air_auto"
	powerPolicyNode = "/sys/class/power_supply/bq2560x_charger/device/u30air_policy"
	powerPolicyConf = "/etc/airsim-power.conf"
	powerPD         = "/sys/class/power_supply/sprd-tcpm-source-psy-sc27xx-pd/"
	powerFG         = "/sys/class/power_supply/sc27xx-fgu/"
)

func (a *deviceAdmin) powerState() string {
	switch state := a.text(powerNode); state {
	case "off", "negotiating", "active", "dcp", "rollback_pending":
		return state
	}
	return ""
}

func (a *deviceAdmin) u30Board() string {
	// Older U30 OpenWrt images only have the board-specific DT node.
	// A present but unreadable, empty or conflicting marker is a hard veto.
	const marker = "/etc/mu300-device"
	if _, err := os.Lstat(a.path(marker)); !os.IsNotExist(err) {
		if err != nil || a.text(marker) != "u30air" {
			return "设备标识不匹配。"
		}
	}
	if a.text("/sys/firmware/devicetree/base/charger_policy_service/compatible") != "zte,charger-policy-service" {
		return "仅支持已识别的 U30 Air。"
	}
	return ""
}

func (a *deviceAdmin) powerSupport() string {
	if reason := a.u30Board(); reason != "" {
		return reason
	}
	if a.text("/proc/sys/kernel/osrelease") != verifiedAudioKernel {
		return "仅支持 U30 Air 原版 5.4.254 内核。"
	}
	if a.powerState() == "" {
		return "未检测到 3A 充电驱动，更新 LuCI 不会自动加载驱动。"
	}
	switch a.text("/proc/driver/chg_name") {
	case "bq25601", "sgm41511", "upm6910h":
		return ""
	}
	return "充电芯片未知或尚未适配。"
}

// TCPM current_now is the contract limit in this driver. Only the fuel
// gauge reports measured battery current, which can also be negative.
func (a *deviceAdmin) powerStatus() map[string]any {
	result := map[string]any{"supported": false}
	if reason := a.powerSupport(); reason != "" {
		result["reason"] = reason
	} else {
		result["supported"] = true
		result["state"] = a.powerState()
		result["auto_state"] = a.text(powerAutoNode)
	}
	for name, file := range map[string]string{
		"battery_ua": powerFG + "current_now", "temp_decic": powerFG + "temp",
		"battery_uv":  powerFG + "voltage_now",
		"contract_uv": powerPD + "voltage_now", "contract_ua": powerPD + "current_now",
	} {
		if n, err := strconv.ParseInt(a.text(file), 10, 32); err == nil {
			result[name] = n
		}
	}
	usbType := a.text(powerPD + "usb_type")
	// sprd_tcpm_psy_get_online distinguishes fixed (1) from active PPS (2).
	// usb_type alone only tells us that the source advertises PPS.
	current, _ := result["contract_ua"].(int64)
	result["fixed_online"] = a.text(powerPD+"online") == "1" &&
		(strings.Contains(usbType, "[PD]") || strings.Contains(usbType, "[PD_PPS]")) &&
		result["contract_uv"] == int64(5000000) && current > 0
	return result
}

func parsePowerPolicy(text string) ([4]int, bool) {
	var values [4]int
	fields := strings.Fields(text)
	if len(fields) != len(values) {
		return values, false
	}
	for i, field := range fields {
		n, err := strconv.Atoi(field)
		if err != nil {
			return values, false
		}
		values[i] = n
	}
	if values[0] < 0 || values[0] > 1 || values[1] < 40 || values[1] > 45 ||
		values[2] < 30 || values[2] >= values[1] || values[3] < 10 || values[3] > 600 {
		return values, false
	}
	return values, true
}

func (a *deviceAdmin) policyDriver() bool {
	if a.text("/proc/driver/chg_name") != "upm6910h" {
		return false
	}
	switch a.text(powerAutoNode) {
	case "disabled", "paused", "waiting", "ready", "cooling", "dcp_ready", "dcp_cooling":
		return true
	}
	return false
}

func (a *deviceAdmin) powerPolicy() map[string]any {
	result := map[string]any{"supported": false}
	if reason := a.powerSupport(); reason != "" {
		result["reason"] = reason
		return result
	}
	values, ok := parsePowerPolicy(a.text(powerPolicyNode))
	if !ok || !a.policyDriver() {
		result["reason"] = "自动策略需要 UPM6910H 和匹配的新版驱动。"
		return result
	}
	result["supported"] = true
	result["auto"] = values[0]
	result["stop_c"] = values[1]
	result["resume_c"] = values[2]
	result["retry_s"] = values[3]
	return result
}

func (a *deviceAdmin) writePolicyNode(v [4]int) error {
	auto, stop, resume, retry := v[0], v[1], v[2], v[3]
	value := fmt.Sprintf("%d %d %d %d\n", auto, stop, resume, retry)
	f, err := os.OpenFile(a.path(powerPolicyNode), os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return errors.New("无法打开充电参数节点")
	}
	n, err := f.WriteString(value)
	closeErr := f.Close()
	if err != nil || closeErr != nil || n != len(value) {
		return errors.New("充电参数未确认，请刷新后重试")
	}
	if got, ok := parsePowerPolicy(a.text(powerPolicyNode)); !ok || got != v {
		return errors.New("充电参数回读不一致")
	}
	return nil
}

func (a *deviceAdmin) setPowerPolicy(r deviceRequest) (map[string]any, error) {
	if r != (deviceRequest{Action: "power_policy_set", Confirm: true, Auto: r.Auto, StopC: r.StopC, ResumeC: r.ResumeC, RetryS: r.RetryS}) || r.Auto == nil || (*r.Auto != 0 && *r.Auto != 1) ||
		r.StopC < 40 || r.StopC > 45 || r.ResumeC < 30 || r.ResumeC >= r.StopC ||
		r.RetryS < 10 || r.RetryS > 600 {
		return nil, errors.New("充电参数超出允许范围")
	}
	if reason := a.powerSupport(); reason != "" {
		return nil, errors.New(reason)
	}
	if !a.policyDriver() || kernelConfigDigest(a.path("/proc/config.gz")) != verifiedAudioConfig {
		return nil, errors.New("需要匹配的 U30 Air 5.4 配置和新版 UPM6910H 驱动")
	}
	return a.savePowerPolicy([4]int{*r.Auto, r.StopC, r.ResumeC, r.RetryS})
}

func (a *deviceAdmin) savePowerPolicy(next [4]int) (map[string]any, error) {
	if next[0] == 1 {
		runtime, err := managementLock(a.data, false)
		if err != nil {
			return nil, err
		}
		defer runtime.Close()
		install, err := updateFileLock(a.data, "update-install.lock")
		if err != nil {
			return nil, err
		}
		defer install.Close()
	}
	lock, err := updateFileLock(a.data, "power-policy.lock")
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	old, ok := parsePowerPolicy(a.text(powerPolicyNode))
	if !ok {
		return nil, errors.New("当前充电驱动不支持可调参数，请先更新驱动")
	}
	// Policy writes never start charging. Withdrawing must work even during a call.
	if err := a.writePolicyNode(next); err != nil {
		return nil, err
	}
	if err := a.write(powerPolicyConf, []byte(policyConfig(next))); err != nil {
		// Never re-arm auto after the user asked to disable it.
		if next[0] == 0 {
			old[0] = 0
		}
		if a.writePolicyNode(old) != nil {
			return nil, errors.New("无法保存配置，驱动回退未确认，请检查充电状态")
		}
		return nil, errors.New("未保存开机配置，请检查存储后重试。重启可能恢复原设置")
	}
	return a.powerPolicy(), nil
}

func (a *deviceAdmin) setPower(r deviceRequest) (map[string]any, error) {
	if !r.Confirm || (r.Mode != "on" && r.Mode != "off") ||
		r != (deviceRequest{Action: "power_3a_set", Confirm: true, Mode: r.Mode}) {
		return nil, errors.New("请明确确认开启或关闭 3A 充电")
	}
	if reason := a.powerSupport(); reason != "" {
		return nil, errors.New(reason)
	}
	if r.Mode == "on" {
		if kernelConfigDigest(a.path("/proc/config.gz")) != verifiedAudioConfig {
			return nil, errors.New("无法确认 5.4 内核配置，未申请升流")
		}
		if err := a.enablePower(); err != nil {
			return nil, err
		}
	} else if err := a.writePowerNode(false); err != nil {
		// Withdrawal must remain available during a call or maintenance.
		return nil, err
	}
	return a.powerStatus(), nil
}

// The Agent holds a shared management lock for its lifetime. Share it while
// checking idle, but exclude installers, maintenance jobs and concurrent starts.
func (a *deviceAdmin) enablePower() error { return a.startPower(context.Background(), false) }

func (a *deviceAdmin) startPower(parent context.Context, automatic bool) error {
	runtime, err := managementLock(a.data, false)
	if err != nil {
		return errors.New("正在维护设备，暂不能开启 3A 充电")
	}
	defer runtime.Close()
	install, err := updateFileLock(a.data, "update-install.lock")
	if err != nil {
		return errors.New("更新或充电操作进行中，请稍后再试")
	}
	defer install.Close()
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	if nativeSMSUpdateIdle(ctx, runUpdateCommand) != nil {
		return errors.New("短信正在发送或状态未知，暂不能开启 3A 充电")
	}
	if err := a.idle(); err != nil {
		return err
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	if a.powerState() != "off" {
		return errors.New("当前状态已变化，请刷新后再操作")
	}
	if automatic {
		// Re-read after the potentially slow modem query. The driver separately
		// checks policy and the per-attachment manual veto under power_lock.
		lock, err := updateFileLock(a.data, "power-policy.lock")
		if err != nil {
			return err
		}
		defer lock.Close()
		command := a.autoCommand()
		if command == "" || parent.Err() != nil {
			return errors.New("自动快充条件已变化")
		}
		return a.powerCommand(command)
	}
	return a.writePowerNode(true)
}

// sysfs commands are single writes. Never create/truncate files or retry.
func (a *deviceAdmin) writePowerNode(enable bool) error {
	value := "0\n"
	if enable {
		value = "1\n"
	}
	return a.powerCommand(value)
}

func (a *deviceAdmin) powerCommand(value string) error {
	f, err := os.OpenFile(a.path(powerNode), os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return errors.New("无法打开 3A 充电驱动")
	}
	n, err := f.WriteString(value)
	closeErr := f.Close()
	if err != nil || closeErr != nil || n != len(value) {
		if value != "0\n" && (errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOLINK)) {
			return errors.New("驱动拒绝升流，请检查固定 5 V PD 电源、电池温度和原厂限流状态")
		}
		return errors.New("充电操作未确认，请重新读取状态，若持续回退请断开充电电源")
	}
	return nil
}
