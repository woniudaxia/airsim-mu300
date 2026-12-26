// SPDX-License-Identifier: GPL-2.0-only
/* Included only by the pinned U30 Air SQC charger. All slow paths hold
 * power_lock. The USB PHY notifier only invalidates the attachment. */
#define U30_PD_NAME "sprd-tcpm-source-psy-sc27xx-pd"
#define U30_PDO SPRD_PDO_FIXED(5000, 3000, 0)
#define U30_IIN ((3000 - BQ2560X_REG00_IINLIM_BASE) / BQ2560X_REG00_IINLIM_LSB)
#define U30_DCP_IIN ((2000 - BQ2560X_REG00_IINLIM_BASE) / BQ2560X_REG00_IINLIM_LSB)
#define U30_BOOT_IIN ((1000 - BQ2560X_REG00_IINLIM_BASE) / BQ2560X_REG00_IINLIM_LSB)
#define U30_USB_IIN ((500 - BQ2560X_REG00_IINLIM_BASE) / BQ2560X_REG00_IINLIM_LSB)
#define U30_BOOT_FCC (2040 / BQ2560X_REG02_ICHG_LSB)
#define U30_FCC (3000 / BQ2560X_REG02_ICHG_LSB)

static unsigned int u30_stop_c(struct bq2560x_charger_info *info)
{
	unsigned int v = READ_ONCE(info->u30_stop_c);
	if (strcmp(info->name, "upm6910h"))
		return 40;
	return v >= 40 && v <= 45 ? v : 45;
}

static unsigned int u30_resume_c(struct bq2560x_charger_info *info)
{
	unsigned int stop = u30_stop_c(info);
	unsigned int v = READ_ONCE(info->u30_resume_c);
	return v >= 30 && v < stop ? v : (stop > 43 ? 42 : stop - 1);
}

static unsigned int u30_retry_s(struct bq2560x_charger_info *info)
{
	unsigned int v = READ_ONCE(info->u30_retry_s);
	return v >= 10 && v <= 600 ? v : 30;
}

/* Neither probe nor the USB notifier may start charging. Only the
 * privileged supervisor can request auto after checking idle and install
 * locks. A manual stop vetoes stale requests until USB detach. */
static bool u30_auto_ready(struct bq2560x_charger_info *info)
{
	return info->init_finished && !info->suspended && info->u30_auto_mode &&
		!strcmp(info->name, "upm6910h") && !atomic_read(&info->u30_paused) &&
		!info->u30_input_voted && !info->u30_fcc_voted && READ_ONCE(info->limit);
}

static bool u30_temperature_ok(struct bq2560x_charger_info *info, int temp)
{
	if (temp < 150)
		return false;
	if (temp >= u30_stop_c(info) * 10)
		info->u30_cooling = true;
	else if (temp <= u30_resume_c(info) * 10)
		info->u30_cooling = false;
	return !info->u30_cooling;
}

static bool u30_fixed(u32 pdo, int ma)
{
	return sprd_pdo_type(pdo) == SPRD_PDO_TYPE_FIXED &&
		sprd_pdo_fixed_voltage(pdo) == 5000 &&
		sprd_pdo_max_current(pdo) >= ma;
}

static bool u30_battery_ok(struct bq2560x_charger_info *info)
{
	struct power_supply *fg;
	union power_supply_propval v = { 0 };
	bool ok;
	bool upm = !strcmp(info->name, "upm6910h");

	if (!info->init_finished || info->suspended || info->otg_enable ||
	    info->hw_mode != BQ25601_MASTER || !READ_ONCE(info->limit) ||
	    info->client->addr != 0x6b || !info->u30_board ||
	    (strcmp(info->name, "bq25601") && strcmp(info->name, "sgm41511") &&
	     strcmp(info->name, "upm6910h")))
		return false;

	fg = power_supply_get_by_name(BQ2560X_BATTERY_NAME);
	if (!fg)
		return false;
	/* On this specific FGU CONSTANT_CHARGE_VOLTAGE is measured VBUS. */
	ok = !power_supply_get_property(fg, POWER_SUPPLY_PROP_PRESENT, &v) &&
		v.intval == 1 &&
		!power_supply_get_property(fg, POWER_SUPPLY_PROP_HEALTH, &v) &&
		v.intval == POWER_SUPPLY_HEALTH_GOOD &&
		!power_supply_get_property(fg, POWER_SUPPLY_PROP_TEMP, &v) &&
		u30_temperature_ok(info, v.intval) &&
		!power_supply_get_property(fg, POWER_SUPPLY_PROP_VOLTAGE_NOW, &v) &&
		v.intval >= 3300000 && v.intval < (upm ? 4300000 : 4250000) &&
		!power_supply_get_property(fg, POWER_SUPPLY_PROP_CONSTANT_CHARGE_VOLTAGE, &v) &&
		v.intval >= (upm ? 4400000 : 4750000) && v.intval <= 5250000;
	power_supply_put(fg);
	return ok;
}

static int u30_checked_write(struct bq2560x_charger_info *info,
			     u8 reg, u8 mask, u8 value)
{
	u8 actual;

	if (bq2560x_update_bits(info, reg, mask, value) ||
	    bq2560x_read(info, reg, &actual) || (actual & mask) != value)
		return -EIO;
	return 0;
}

/* The PHY notifier supplies a ceiling in mA, not a negotiated contract.
 * Check it again under the TCPM lock before touching the input limit. */
static bool u30_dcp_candidate(struct bq2560x_charger_info *info)
{
	return !strcmp(info->name, "upm6910h") && info->usb_phy &&
		READ_ONCE(info->usb_phy->chg_type) == DCP_TYPE &&
		READ_ONCE(info->limit) >= 2000;
}

/* Only raise untouched vendor boot settings after source classification.
 * Once SQC votes a lower limit we never reinterpret it as a boot default. */
static int u30_charge(struct bq2560x_charger_info *info, bool check_only, bool dcp)
{
	u8 input, control, fcc, status, fault, dpm;

	if (bq2560x_read(info, BQ2560X_REG_00, &input) ||
	    bq2560x_read(info, BQ2560X_REG_01, &control) ||
	    bq2560x_read(info, BQ2560X_REG_02, &fcc) ||
	    bq2560x_read(info, BQ2560X_REG_08, &status) ||
	    bq2560x_read(info, BQ2560X_REG_09, &fault) ||
	    bq2560x_read(info, BQ2560X_REG_0A, &dpm))
		return -EIO;
	if ((input & BQ2560X_REG00_ENHIZ_MASK) ||
	    (control & BQ2560X_REG01_OTG_CONFIG_MASK) ||
	    !(control & BQ2560X_REG01_CHG_CONFIG_MASK) ||
	    !(status & BQ2560X_REG08_PG_STAT_MASK) ||
	    (status & BQ2560X_REG08_THERM_STAT_MASK) || fault ||
	    (status & BQ2560X_REG08_CHRG_STAT_MASK) !=
	    (BQ2560X_REG08_CHRG_STAT_FASTCHG << BQ2560X_REG08_CHRG_STAT_SHIFT) ||
	    !(dpm & BQ2560X_REG0A_VBUS_GD_MASK) ||
	    (dpm & (BQ2560X_REG0A_VINDPM_STAT_MASK | BQ2560X_REG0A_ACOV_STAT_MASK)))
		return -EPERM;

	/* The vendor probe identifies UPM by PN, sub-ID and register A7.
	 * Both paths require the observed UPM register profile. */
	if (!strcmp(info->name, "upm6910h")) {
		u8 id, cv;

		if (check_only || info->u30_input_voted || info->u30_fcc_voted ||
		    bq2560x_read(info, BQ2560X_REG_0B, &id) || id != 0x14 ||
		    bq2560x_read(info, BQ2560X_REG_04, &cv) ||
		    (cv & BQ2560X_REG04_VREG_MASK) != 0x70 ||
		    status != 0x34 || control != 0x9a ||
		    (!info->u30_active && !dcp && (input != U30_USB_IIN || fcc != 0xa2)))
			return -EPERM;
		if (dcp) {
			/* No FCC or VINDPM changes on a non-PD source. */
			if (fcc != 0xa2 || !u30_dcp_candidate(info) ||
			    atomic_read(&info->u30_lost))
				return -EPERM;
			if (info->u30_active)
				return input == U30_DCP_IIN ? 0 : -ECANCELED;
			if (input != U30_USB_IIN && input != U30_BOOT_IIN)
				return -EPERM;
			info->u30_input_restore = input;
			info->u30_dcp = true;
			if (u30_checked_write(info, BQ2560X_REG_00,
					      BQ2560X_REG00_IINLIM_MASK, U30_DCP_IIN))
				return -EIO;
			info->u30_active = true;
			return 0;
		}
	} else if ((input & BQ2560X_REG00_IINLIM_MASK) < U30_IIN &&
		   ((input & BQ2560X_REG00_IINLIM_MASK) != U30_BOOT_IIN ||
		    info->u30_input_voted)) {
		return -EPERM;
	}
	input &= BQ2560X_REG00_IINLIM_MASK;
	fcc &= BQ2560X_REG02_ICHG_MASK;
	if (info->u30_active)
		return input == U30_IIN && fcc == U30_FCC ? 0 : -ECANCELED;
	if ((fcc != U30_BOOT_FCC && fcc != U30_FCC) ||
	    (info->u30_fcc_voted && fcc != U30_FCC))
		return -EPERM;
	if (check_only)
		return input == U30_BOOT_IIN ? 0 : -EPERM;
	if (!strcmp(info->name, "upm6910h") && !info->u30_vindpm_changed) {
		u8 vd;

		if (bq2560x_read(info, BQ2560X_REG_06, &vd))
			return -EIO;
		if (atomic_read(&info->u30_lost))
			return -ENOLINK;
		if ((vd & BQ2560X_REG06_VINDPM_MASK) != 6)
			return -EPERM;
		{
			info->u30_vindpm_restore =
				vd & BQ2560X_REG06_VINDPM_MASK;
			info->u30_vindpm_changed = true;
			if (u30_checked_write(info, BQ2560X_REG_06,
					      BQ2560X_REG06_VINDPM_MASK, 5))
				return -EIO;
		}
	}
	/* Clamp a factory 3.2 A ceiling. Never put 3.2 A back on a 3 A port. */
	if (atomic_read(&info->u30_lost))
		return -ENOLINK;
	info->u30_input_restore = input < U30_IIN ? input : 0;
	if (input != U30_IIN && u30_checked_write(info, BQ2560X_REG_00,
						 BQ2560X_REG00_IINLIM_MASK, U30_IIN))
		return -EIO;
	if (fcc != U30_FCC) {
		if (atomic_read(&info->u30_lost))
			return -ENOLINK;
		info->u30_restore = true; /* Includes failed write/readback. */
		if (u30_checked_write(info, BQ2560X_REG_02,
				      BQ2560X_REG02_ICHG_MASK, U30_FCC))
			return -EIO;
	}
	info->u30_active = true;
	return 0;
}

static bool u30_sink(struct sprd_tcpm_port *p)
{
	return p->attached && p->vbus_present && p->vbus_charge &&
		!p->vbus_source && p->pwr_role == TYPEC_SINK &&
		!p->power_role_swap && !p->pps_data.active && p->pd_capable &&
		p->explicit_contract && p->supply_voltage == 5000 &&
		p->nr_source_caps && u30_fixed(p->source_caps[0], 3000) &&
		p->nr_snk_default_pdo && u30_fixed(p->snk_default_pdo[0], 3000);
}

/* Source_Capabilities alone cannot authorize a current change. Only
 * PS_RDY updates current_limit. One request at most per manual start. */
static int u30_step(struct bq2560x_charger_info *info, bool dcp)
{
	struct power_supply *psy;
	struct sprd_tcpm_port *p;
	u32 pdo = U30_PDO;
	bool request = false;
	int ret = -ENOLINK;

	if (atomic_read(&info->u30_lost) || !u30_battery_ok(info))
		return -EPERM;
	psy = power_supply_get_by_name(U30_PD_NAME);
	if (!psy)
		return -ENODEV;
	p = power_supply_get_drvdata(psy);
	if (!p || p->psy != psy)
		goto put;

	mutex_lock(&p->lock);
	if (dcp) {
		if (u30_dcp_candidate(info) && p->state == SNK_READY &&
		    p->attached && p->vbus_present && p->vbus_charge &&
		    !p->vbus_source &&
		    p->pwr_role == TYPEC_SINK && !p->power_role_swap &&
		    !p->pd_capable && !p->explicit_contract && !p->pps_data.active)
			ret = u30_charge(info, false, true);
		goto unlock;
	}
	if (!u30_sink(p) || atomic_read(&info->u30_lost) ||
	    (!strcmp(info->name, "upm6910h") &&
	     p->usb_type != POWER_SUPPLY_USB_TYPE_PD &&
	     p->usb_type != POWER_SUPPLY_USB_TYPE_PD_PPS))
		goto unlock;
	if (!info->u30_active && info->u30_pd &&
	    !time_before(jiffies, info->u30_deadline))
		goto unlock;
	if (p->state == SNK_READY && p->current_limit == 3000 &&
	    p->nr_snk_pdo && u30_fixed(p->snk_pdo[0], 3000)) {
		ret = u30_charge(info, false, false);
	} else if (!info->u30_active && !info->u30_pd &&
		   p->state == SNK_READY && p->current_limit == 2000 &&
		   p->nr_snk_pdo == 1 &&
		   p->snk_pdo[0] == SPRD_PDO_FIXED(5000, 2000, 0) &&
		   p->operating_snk_mw == 10000) {
		/* Only upgrade the driver's fixed 2 A fallback. */
		if (!u30_charge(info, true, false))
			request = true;
	} else if (!info->u30_active && info->u30_pd) {
		ret = 0;
	}
unlock:
	mutex_unlock(&p->lock);
	if (request && !atomic_read(&info->u30_lost)) {
		ret = sprd_tcpm_update_sink_capabilities(p, &pdo, 1, 15000);
		if (!ret) {
			info->u30_pd = true;
			info->u30_deadline = jiffies + msecs_to_jiffies(3000);
		}
	}
put:
	power_supply_put(psy);
	return atomic_read(&info->u30_lost) ? -ENOLINK : ret;
}

static int u30_stop_locked(struct bq2560x_charger_info *info)
{
	struct power_supply *psy;
	struct sprd_tcpm_port *p;
	u32 fallback = SPRD_PDO_FIXED(5000, 2000, 0);
	bool ours = false;
	u8 fcc;
	int ret = 0;

	info->u30_active = false;
	if (info->u30_restore) {
		if (bq2560x_read(info, BQ2560X_REG_02, &fcc) ||
		    ((fcc & BQ2560X_REG02_ICHG_MASK) == U30_FCC &&
		     u30_checked_write(info, BQ2560X_REG_02,
				       BQ2560X_REG02_ICHG_MASK, U30_BOOT_FCC)))
			ret = -EIO;
		else
			info->u30_restore = false;
	}
	/* Attempt both reductions even if one I2C transaction failed. */
	if (info->u30_input_restore) {
		u8 input, owned = info->u30_dcp ? U30_DCP_IIN : U30_IIN;

		if (bq2560x_read(info, BQ2560X_REG_00, &input) ||
		    ((input & BQ2560X_REG00_IINLIM_MASK) == owned &&
		     u30_checked_write(info, BQ2560X_REG_00,
				       BQ2560X_REG00_IINLIM_MASK, info->u30_input_restore)))
			ret = -EIO;
		else
			info->u30_input_restore = 0;
	}
	/* A native input vote can clear the saved limit before yield. */
	if (!info->u30_input_restore)
		info->u30_dcp = false;
	if (info->u30_vindpm_changed) {
		u8 vd;

		if (bq2560x_read(info, BQ2560X_REG_06, &vd) ||
		    ((vd & BQ2560X_REG06_VINDPM_MASK) == 5 &&
		     u30_checked_write(info, BQ2560X_REG_06,
					 BQ2560X_REG06_VINDPM_MASK,
					 info->u30_vindpm_restore)))
			ret = -EIO;
		else
			info->u30_vindpm_changed = false;
	}
	if (ret || !info->u30_pd)
		return ret;
	/* TCPM restores its own default PDOs on detach. Never restore an
	 * old request on a replacement cable or over a new native policy. */
	if (!atomic_read(&info->u30_lost)) {
		psy = power_supply_get_by_name(U30_PD_NAME);
		if (!psy)
			return -ENODEV;
		p = power_supply_get_drvdata(psy);
		if (p && p->psy == psy) {
			mutex_lock(&p->lock);
			ours = p->attached && p->pwr_role == TYPEC_SINK &&
				!p->pps_data.active && p->nr_snk_pdo == 1 &&
				p->snk_pdo[0] == U30_PDO && p->operating_snk_mw == 15000;
			mutex_unlock(&p->lock);
			if (ours && !atomic_read(&info->u30_lost))
				ret = sprd_tcpm_update_sink_capabilities(p, &fallback, 1, 10000);
		}
		power_supply_put(psy);
	}
	if (!ret)
		info->u30_pd = false;
	return ret;
}

static void u30_yield(struct bq2560x_charger_info *info)
{
	if (info->u30_active || info->u30_pd) {
		dev_info(info->dev,
			 "u30 yield: active=%d pd=%d fcc_voted=%d input_voted=%d\n",
			 info->u30_active, info->u30_pd,
			 info->u30_fcc_voted, info->u30_input_voted);
		info->u30_restore_failed = true;
		mod_delayed_work(system_wq, &info->u30_work, 0);
	}
}

static void u30_quiesce(struct bq2560x_charger_info *info)
{
	mutex_lock(&info->power_lock);
	info->init_finished = 0;
	if (u30_stop_locked(info))
		dev_err(info->dev, "3A rollback failed\n");
	mutex_unlock(&info->power_lock);
	cancel_delayed_work_sync(&info->u30_work);
}

static void u30_monitor(struct work_struct *work)
{
	struct bq2560x_charger_info *info =
		container_of(to_delayed_work(work), struct bq2560x_charger_info, u30_work);

	mutex_lock(&info->power_lock);
	if (!info->init_finished) {
		mutex_unlock(&info->power_lock);
		return;
	}
	if ((info->u30_active || info->u30_pd) && !info->u30_restore_failed &&
	    u30_step(info, info->u30_dcp))
		info->u30_restore_failed = true;
	if (info->u30_restore_failed)
		info->u30_restore_failed = !!u30_stop_locked(info);
	if (info->u30_active || info->u30_pd || info->u30_restore_failed)
		schedule_delayed_work(&info->u30_work, msecs_to_jiffies(250));
	mutex_unlock(&info->power_lock);
}

static ssize_t u30_show(struct device *dev, struct device_attribute *attr, char *buf)
{
	struct bq2560x_charger_info *info = dev_get_drvdata(dev);
	const char *state;

	mutex_lock(&info->power_lock);
	state = info->u30_restore_failed ? "rollback_pending" :
		info->u30_dcp ? "dcp" :
		info->u30_active ? "active" : info->u30_pd ? "negotiating" : "off";
	mutex_unlock(&info->power_lock);
	return scnprintf(buf, PAGE_SIZE, "%s\n", state);
}

static ssize_t u30_store(struct device *dev, struct device_attribute *attr,
			 const char *buf, size_t count)
{
	struct bq2560x_charger_info *info = dev_get_drvdata(dev);
	int ret = 0;

	mutex_lock(&info->power_lock);
	if (sysfs_streq(buf, "0")) {
		atomic_set(&info->u30_paused, 1);
		ret = u30_stop_locked(info);
		info->u30_restore_failed = !!ret;
	} else if (!sysfs_streq(buf, "1") && !sysfs_streq(buf, "auto") &&
		   !sysfs_streq(buf, "auto_dcp")) {
		ret = -EINVAL;
	} else if (!info->init_finished || info->suspended || info->u30_active ||
		   info->u30_pd || info->u30_restore_failed) {
		ret = -EBUSY;
	} else if (!sysfs_streq(buf, "1") && !u30_auto_ready(info)) {
		ret = -EPERM;
	} else {
		atomic_set(&info->u30_lost, 0);
		ret = u30_step(info, sysfs_streq(buf, "auto_dcp"));
		if (ret)
			info->u30_restore_failed = !!u30_stop_locked(info);
		else
			atomic_set(&info->u30_paused, 0);
	}
	if (info->u30_active || info->u30_pd || info->u30_restore_failed)
		mod_delayed_work(system_wq, &info->u30_work, msecs_to_jiffies(250));
	mutex_unlock(&info->power_lock);
	return ret ? ret : (ssize_t)count;
}
static DEVICE_ATTR(u30air_3a, 0600, u30_show, u30_store);

static ssize_t u30_policy_show(struct device *dev,
			       struct device_attribute *attr, char *buf)
{
	struct bq2560x_charger_info *info = dev_get_drvdata(dev);

	int n;

	mutex_lock(&info->power_lock);
	n = scnprintf(buf, PAGE_SIZE, "%u %u %u %u\n",
			 info->u30_auto_mode ? 1 : 0, u30_stop_c(info),
			 u30_resume_c(info), u30_retry_s(info));
	mutex_unlock(&info->power_lock);
	return n;
}

static ssize_t u30_policy_store(struct device *dev,
				struct device_attribute *attr,
				const char *buf, size_t count)
{
	struct bq2560x_charger_info *info = dev_get_drvdata(dev);
	unsigned int auto_mode, stop, resume, retry;
	char tail;
	int ret = 0;

	if (sscanf(buf, "%u %u %u %u %c", &auto_mode, &stop, &resume,
		   &retry, &tail) != 4 || auto_mode > 1 ||
	    stop < 40 || stop > 45 || resume < 30 || resume >= stop ||
	    retry < 10 || retry > 600)
		return -EINVAL;

	mutex_lock(&info->power_lock);
	if (!info->init_finished || !info->u30_board ||
	    strcmp(info->name, "upm6910h")) {
		ret = -ENODEV;
		goto out;
	}
	info->u30_auto_mode = auto_mode;
	info->u30_stop_c = stop;
	info->u30_resume_c = resume;
	info->u30_retry_s = retry;
	if (!auto_mode) {
		ret = u30_stop_locked(info);
		info->u30_restore_failed = !!ret;
	}
	if (info->u30_restore_failed || info->u30_active || info->u30_pd)
		mod_delayed_work(system_wq, &info->u30_work, 0);
out:
	mutex_unlock(&info->power_lock);
	return ret ? ret : (ssize_t)count;
}
static DEVICE_ATTR(u30air_policy, 0600, u30_policy_show, u30_policy_store);

static ssize_t u30_auto_show(struct device *dev,
			     struct device_attribute *attr, char *buf)
{
	struct bq2560x_charger_info *info = dev_get_drvdata(dev);
	const char *state;

	mutex_lock(&info->power_lock);
	state = !info->u30_auto_mode ? "disabled" :
		atomic_read(&info->u30_paused) ? "paused" :
		!u30_auto_ready(info) ? "waiting" :
		u30_dcp_candidate(info) ? (info->u30_cooling ? "dcp_cooling" : "dcp_ready") :
		info->u30_cooling ? "cooling" : "ready";
	mutex_unlock(&info->power_lock);
	return scnprintf(buf, PAGE_SIZE, "%s\n", state);
}
static DEVICE_ATTR(u30air_auto, 0400, u30_auto_show, NULL);
