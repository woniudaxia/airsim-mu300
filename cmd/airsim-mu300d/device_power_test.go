package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func powerAdmin(t *testing.T) *deviceAdmin {
	t.Helper()
	a := testAdmin(t)
	a.data = t.TempDir()
	putAdmin(t, a, "/etc/mu300-device", "u30air\n")
	putAdmin(t, a, "/sys/firmware/devicetree/base/charger_policy_service/compatible", "zte,charger-policy-service\x00")
	putAdmin(t, a, "/proc/sys/kernel/osrelease", verifiedAudioKernel)
	putAdmin(t, a, "/proc/driver/chg_name", "bq25601")
	putAdmin(t, a, powerNode, "off\n")
	return a
}
func TestPowerGuard(t *testing.T) {
	if !deviceReadActions["power_3a"] || deviceReadActions["power_3a_set"] ||
		!deviceReadActions["power_policy"] || deviceReadActions["power_policy_set"] ||
		!deviceWriteActions["power_3a_set"] || deviceWriteActions["power_3a"] ||
		!deviceWriteActions["power_policy_set"] || deviceWriteActions["power_policy"] {
		t.Fatal("incorrect ACL")
	}
	for path, value := range map[string]string{
		"/etc/mu300-device": "f50", "/proc/sys/kernel/osrelease": "6.18.67", "/proc/driver/chg_name": "sgm41513",
		"/sys/firmware/devicetree/base/charger_policy_service/compatible": "other", powerNode: "unknown",
	} {
		a := powerAdmin(t)
		putAdmin(t, a, path, value)
		before := a.text(powerNode)
		if a.powerStatus()["supported"] != false {
			t.Fatal(path)
		}
		if _, e := a.dispatch(deviceRequest{Action: "power_3a_set", Mode: "on", Confirm: true}); e == nil || a.text(powerNode) != before {
			t.Fatal("unsupported write", path)
		}
	}
}

func TestPowerPolicy(t *testing.T) {
	a := powerAdmin(t)
	putAdmin(t, a, "/proc/driver/chg_name", "upm6910h")
	putAdmin(t, a, powerAutoNode, "ready")
	putAdmin(t, a, powerPolicyNode, "1 45 42 30\n")
	r, err := a.dispatch(deviceRequest{Action: "power_policy"})
	if err != nil || r["supported"] != true || r["auto"] != 1 || r["stop_c"] != 45 ||
		r["resume_c"] != 42 || r["retry_s"] != 30 {
		t.Fatal(r, err)
	}
	auto := 0
	request := deviceRequest{Action: "power_policy_set", Confirm: true, Auto: &auto,
		StopC: 44, ResumeC: 40, RetryS: 60}
	if _, err := a.dispatch(request); err == nil {
		t.Fatal("unverified config allowed")
	}
	r, err = a.savePowerPolicy([4]int{0, 44, 40, 60})
	if err != nil || r["auto"] != 0 || r["stop_c"] != 44 ||
		a.text(powerPolicyNode) != "0 44 40 60" ||
		a.text(powerPolicyConf) != "AUTO=0\nSTOP_C=44\nRESUME_C=40\nRETRY_S=60" {
		t.Fatal(r, err, a.text(powerPolicyNode), a.text(powerPolicyConf))
	}
	before := a.text(powerPolicyNode)
	request.ResumeC = 46
	if _, err := a.dispatch(request); err == nil || a.text(powerPolicyNode) != before {
		t.Fatal("accepted resume temperature >= stop temperature")
	}
}
func TestPowerReadAndRefusal(t *testing.T) {
	a := powerAdmin(t)
	putAdmin(t, a, powerPD+"online", "1")
	putAdmin(t, a, powerPD+"usb_type", "C [PD] PD_PPS")
	putAdmin(t, a, powerPD+"voltage_now", "5000000")
	putAdmin(t, a, powerPD+"current_now", "3000000")
	putAdmin(t, a, powerFG+"current_now", "-712000")
	putAdmin(t, a, powerFG+"voltage_now", "4075000")
	putAdmin(t, a, powerFG+"temp", "invalid")
	for _, state := range []string{"negotiating", "active", "rollback_pending", "off"} {
		putAdmin(t, a, powerNode, state+"\n")
		r, err := a.dispatch(deviceRequest{Action: "power_3a"})
		if err != nil || r["supported"] != true || r["state"] != state || r["battery_ua"] != int64(-712000) || r["battery_uv"] != int64(4075000) || r["contract_ua"] != int64(3000000) || r["fixed_online"] != true || r["temp_decic"] != nil {
			t.Fatal(r, err)
		}
	}
	putAdmin(t, a, powerPD+"usb_type", "C PD [PD_PPS]")
	putAdmin(t, a, powerPD+"voltage_now", "5000000")
	if r, err := a.dispatch(deviceRequest{Action: "power_3a"}); err != nil || r["fixed_online"] != true {
		t.Fatal("advertised PPS hid a live fixed 5 V / 3 A contract", r)
	}
	writeKernelFixture(t, a.root, "/proc/config.gz", gzipFixture(t, "CONFIG_OTHER=y\n"))
	for _, r := range []deviceRequest{
		{Mode: "off"}, {Confirm: true}, {Mode: "1", Confirm: true}, {Mode: "off", Confirm: true, Payload: "other"}, {Mode: "on", Confirm: true},
	} {
		r.Action = "power_3a_set"
		if _, err := a.dispatch(r); err == nil || a.text(powerNode) != "off" {
			t.Fatal("invalid request or wrong kernel config accepted", r)
		}
	}
}
func TestPowerFixedNode(t *testing.T) {
	a := powerAdmin(t)
	for _, enable := range []bool{true, false} {
		putAdmin(t, a, powerNode, "xx")
		if err := a.writePowerNode(enable); err != nil {
			t.Fatal(err)
		}
		if a.text(powerNode) != map[bool]string{true: "1", false: "0"}[enable] {
			t.Fatal("wrong command")
		}
	}
	if err := os.Remove(a.path(powerNode)); err != nil {
		t.Fatal(err)
	}
	if a.writePowerNode(true) == nil {
		t.Fatal("absent device created")
	}
	if err := os.Symlink(a.path("/etc/mu300-device"), a.path(powerNode)); err != nil {
		t.Fatal(err)
	}
	if a.writePowerNode(true) == nil || a.text("/etc/mu300-device") != "u30air" {
		t.Fatal("followed symlink")
	}
}

func TestU30OpenWrtChargerIdentification(t *testing.T) {
	a := powerAdmin(t)
	if err := os.Remove(a.path("/etc/mu300-device")); err != nil {
		t.Fatal(err)
	}
	putAdmin(t, a, "/proc/driver/chg_name", "upm6910h")
	putAdmin(t, a, powerPD+"online", "1")
	putAdmin(t, a, powerPD+"usb_type", "[C] PD PD_PPS")
	if r := a.powerStatus(); r["supported"] != true || r["fixed_online"] != false {
		t.Fatal(r)
	}
	if err := os.Remove(a.path(powerNode)); err != nil {
		t.Fatal(err)
	}
	putAdmin(t, a, powerFG+"temp", "273")
	if r := a.powerStatus(); r["supported"] != false || r["temp_decic"] != int64(273) {
		t.Fatal(r)
	}
	putAdmin(t, a, powerNode, "off")
	putAdmin(t, a, "/etc/mu300-device", "")
	if a.powerSupport() == "" {
		t.Fatal("empty marker accepted")
	}
}

func TestPowerWhileServiceRunning(t *testing.T) {
	a := powerAdmin(t)
	a.data = t.TempDir()
	// Exercise the real pidof exit-code handling without looking at host processes.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pidof"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	service, err := managementLock(a.data, false)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	clcc, sms := "OK", `{"none":true}`
	audio := false
	processUnknown := false
	a.run = func(_ context.Context, name string, args []string, _ []byte) ([]byte, error) {
		switch name {
		case "mu300-at":
			if args[len(args)-1] != "AT+CLCC" {
				t.Fatal(args)
			}
			return []byte(clcc), nil
		case "pidof":
			if processUnknown {
				return nil, errProcessUnknown
			}
			if audio {
				return []byte("123"), nil
			}
			return nil, errors.New("not running")
		case "ubus":
			if strings.Join(args[:3], " ") != "call mu300dash sms_job" {
				t.Fatal(args)
			}
			return []byte(sms), nil
		}
		t.Fatal(name)
		return nil, nil
	}
	blocked := func() {
		t.Helper()
		if err := a.enablePower(); err == nil || a.text(powerNode) != "off" {
			t.Fatalf("unexpected write, err=%v", err)
		}
	}
	clcc = "+CLCC: 1\nOK"
	blocked()
	clcc = ""
	blocked()
	clcc = "OK"
	audio = true
	blocked()
	audio = false
	processUnknown = true
	blocked()
	processUnknown = false
	sms = `{"running":true}`
	blocked()
	sms = `{"done":true}`
	install, err := updateFileLock(a.data, "update-install.lock")
	if err != nil {
		t.Fatal(err)
	}
	blocked()
	install.Close()
	if err := a.enablePower(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(a.text(powerNode), "1\n") {
		t.Fatal("missing sysfs request")
	}
	putAdmin(t, a, powerNode, "off")
	powerAutoFixture(t, a)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if a.startPower(cancelled, true) == nil || a.text(powerNode) != "off" {
		t.Fatal("start after cancellation")
	}
	clcc = "+CLCC: 1\nOK"
	if a.startPower(context.Background(), true) == nil || a.text(powerNode) != "off" {
		t.Fatal("auto start with active call")
	}
	clcc = "OK"
	if err := a.startPower(context.Background(), true); err != nil || a.text(powerNode) != "auto" {
		t.Fatal(err)
	}
	service.Close()
	putAdmin(t, a, powerNode, "off")
	maintenance, err := managementLock(a.data, true)
	if err != nil {
		t.Fatal(err)
	}
	defer maintenance.Close()
	blocked()
	putAdmin(t, a, powerNode, "active")
	if _, err := a.setPower(deviceRequest{Action: "power_3a_set", Mode: "off", Confirm: true}); err != nil || !strings.HasPrefix(a.text(powerNode), "0\n") {
		t.Fatalf("withdrawal blocked: %v", err)
	}
}

func powerAutoFixture(t *testing.T, a *deviceAdmin) {
	t.Helper()
	for k, v := range map[string]string{"/proc/driver/chg_name": "upm6910h", powerNode: "off", powerPolicyNode: "1 45 42 30", powerAutoNode: "ready", powerPolicyConf: policyConfig([4]int{1, 45, 42, 30}), powerPD + "usb_type": "C PD [PD_PPS]", powerPD + "online": "1", powerPD + "current_now": "3000000", powerPD + "voltage_now": "5000000", powerFG + "temp": "430"} {
		putAdmin(t, a, k, v)
	}
}
func TestPowerAutomaticVetoes(t *testing.T) {
	a := powerAdmin(t)
	for k, v := range map[string]string{powerAutoNode: "paused", powerPD + "online": "2", powerPD + "current_now": "2000000", powerPolicyNode: "0 45 42 30", powerPolicyConf: "AUTO=1\nSTOP_C=45\nRESUME_C=42\nRETRY_S=30\nother=1\n", powerFG + "temp": "450", powerNode: "rollback_pending", "/etc/mu300-device": "f50", "/proc/driver/chg_name": "sgm41511"} {
		powerAutoFixture(t, a)
		putAdmin(t, a, "/etc/mu300-device", "u30air")
		if !a.autoEligible() {
			t.Fatal(k, "fixture")
		}
		putAdmin(t, a, k, v)
		if a.autoEligible() {
			t.Fatal(k, "accepted")
		}
	}
	powerAutoFixture(t, a)
	putAdmin(t, a, "/etc/mu300-device", "u30air")
	putAdmin(t, a, powerAutoNode, "cooling")
	if a.autoEligible() {
		t.Fatal("premature restart")
	}
	putAdmin(t, a, powerFG+"temp", "420")
	if !a.autoEligible() {
		t.Fatal("did not resume")
	}
	for _, bad := range []string{"1 46 42 30", "1 40 40 30", "1 45 42 0", "1 45 42 601", "1 45 42 30 0"} {
		if _, ok := parsePowerPolicy(bad); ok {
			t.Fatal(bad)
		}
	}
}
func TestRestorePolicyAndPersistenceFailure(t *testing.T) {
	a := powerAdmin(t)
	powerAutoFixture(t, a)
	putAdmin(t, a, powerPolicyNode, "0 45 42 30\n")
	if !a.restorePowerPolicy() || a.text(powerPolicyNode) != "1 45 42 30" || a.text(powerNode) != "off" {
		t.Fatal("restore must not start")
	}
	putAdmin(t, a, powerPolicyConf, "AUTO=1\nSTOP_C=$(false)\n")
	if _, ok := a.savedPolicy(); ok {
		t.Fatal("untrusted configuration")
	}
	if err := os.Remove(a.path(powerPolicyConf)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(a.path(powerPolicyConf), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.savePowerPolicy([4]int{0, 43, 39, 20}); err == nil || a.text(powerPolicyNode) != "0 45 42 30" {
		t.Fatal("failed persistence re-enabled charging", err)
	}
}

func TestDCPAutoCommand(t *testing.T) {
	a := powerAdmin(t)
	powerAutoFixture(t, a)
	putAdmin(t, a, "/etc/mu300-device", "u30air")
	putAdmin(t, a, powerPD+"online", "0")
	if a.autoEligible() {
		t.Fatal("missing contract")
	}
	putAdmin(t, a, powerAutoNode, "dcp_ready")
	if a.autoCommand() != "auto_dcp\n" {
		t.Fatal("missing DCP request")
	}
	putAdmin(t, a, powerAutoNode, "dcp_cooling")
	if a.autoEligible() {
		t.Fatal("premature DCP restart")
	}
	putAdmin(t, a, powerFG+"temp", "420")
	if a.autoCommand() != "auto_dcp\n" {
		t.Fatal("DCP resume")
	}
	putAdmin(t, a, powerNode, "dcp")
	if a.powerState() != "dcp" || a.autoEligible() {
		t.Fatal("active DCP")
	}
}
