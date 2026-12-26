// SPDX-License-Identifier: GPL-2.0-only
/* Host test. Run the actual sysfs, negotiation, monitor and rollback code. */
#include <assert.h>
#include <errno.h>
#include <stddef.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/types.h>
#define GENMASK(h,l) (((1U << ((h)+1))-1) & ~((1U << (l))-1))
#include "sqc_bq2560x.h"

typedef uint8_t u8;
typedef uint16_t u16;
typedef uint32_t u32;
#define POWER_SUPPLY_USB_TYPE_PD 6
#define POWER_SUPPLY_USB_TYPE_PD_PPS 7
#define TYPEC_SINK 0
#define SNK_READY 25
#define BQ25601_MASTER 0
#define BQ2560X_BATTERY_NAME "sc27xx-fgu"
#define SPRD_PDO_FIXED(v,a,f) ((u32)((v)/50 << 10 | (a)/10 | (f)))
#define SPRD_PDO_TYPE_FIXED 0
#define sprd_pdo_type(v) ((v)>>30)
#define sprd_pdo_fixed_voltage(v) ((int)(((v)>>10)&1023)*50)
#define sprd_pdo_max_current(v) ((int)((v)&1023)*10)
#define atomic_read(p) (*(p))
#define atomic_set(p,n) (*(p)=(n))
#define READ_ONCE(x) (x)
#define WRITE_ONCE(x,v) ((x)=(v))
#define mutex_lock(m) assert((*(m))++ == 0)
#define mutex_unlock(m) assert(--(*(m)) == 0)
#define msecs_to_jiffies(x) (x)
#define time_before(a,b) ((long)((a)-(b)) < 0)
#define sysfs_streq(a,b) (!strcmp(a,b))
#define container_of(p,t,f) ((t *)((char *)(p)-offsetof(t,f)))
#define to_delayed_work(w) (w)
#define mod_delayed_work(q,w,d) ((w)->scheduled = 1)
#define schedule_delayed_work(w,d) ((w)->scheduled = 1)
#define cancel_delayed_work_sync(w) ((w)->scheduled = 0)
#define dev_err(d,s) assert(0)
#define dev_info(d,...) do { } while (0)
#define PAGE_SIZE 64
#define scnprintf snprintf
#define DEVICE_ATTR(n,m,r,w) const int attr_mode_##n = (m) + ((r) == 0) + ((w) == 0)
#define dev_get_drvdata(d) ((d)->info)
#define power_supply_get_drvdata(p) ((p)->data)
struct work_struct { int scheduled; };
struct device_attribute { int unused; };
struct power_supply { void *data; };
struct client { int addr; };
#define DCP_TYPE 2
static struct usb_phy { int chg_type; } phy;
struct bq2560x_charger_info {
	struct usb_phy *usb_phy;
	bool u30_dcp;
	int init_finished, suspended, otg_enable, hw_mode, limit, power_lock, u30_lost;
	struct client *client;
	const char *name;
	bool u30_board, u30_pd, u30_active, u30_restore, u30_restore_failed;
	bool u30_fcc_voted, u30_input_voted;
	int u30_paused;
	u8 u30_input_restore, u30_vindpm_restore;
	bool u30_vindpm_changed, u30_cooling, u30_auto_mode;
	u8 u30_stop_c, u30_resume_c;
	u16 u30_retry_s;
	unsigned long u30_deadline;
	struct work_struct u30_work;
};
struct device { struct bq2560x_charger_info *info; };
struct sprd_tcpm_port {
	int attached, vbus_present, vbus_charge, vbus_source, pwr_role, power_role_swap;
	int usb_type, pd_capable, explicit_contract, supply_voltage, nr_source_caps;
	int nr_snk_default_pdo, nr_snk_pdo, state, current_limit, operating_snk_mw, lock;
	u32 source_caps[1], snk_default_pdo[1], snk_pdo[1];
	struct { int active; } pps_data;
	struct power_supply *psy;
};
enum { POWER_SUPPLY_PROP_PRESENT, POWER_SUPPLY_PROP_HEALTH, POWER_SUPPLY_PROP_TEMP,
	POWER_SUPPLY_PROP_VOLTAGE_NOW, POWER_SUPPLY_PROP_CONSTANT_CHARGE_VOLTAGE };
#define POWER_SUPPLY_HEALTH_GOOD 1
union power_supply_propval { int intval; };
static struct bq2560x_charger_info i;
static struct sprd_tcpm_port p;
static struct device dev = { &i };
static struct power_supply fg, pd = { &p };
static struct client chip;
static unsigned long jiffies;
static int calls, writes, refs, props[5], bad_prop, fail_reg, read_fault, reject;
static u8 reg[12];
static struct power_supply *power_supply_get_by_name(const char *name)
{
	refs++;
	return !strcmp(name, BQ2560X_BATTERY_NAME) ? &fg : &pd;
}
static void power_supply_put(struct power_supply *psy) { refs--; }
static int power_supply_get_property(struct power_supply *psy, int prop,
				     union power_supply_propval *val)
{
	assert(psy == &fg);
	val->intval = props[prop];
	return prop == bad_prop ? -EIO : 0;
}
static int bq2560x_read(struct bq2560x_charger_info *info, u8 addr, u8 *value)
{
	*value = reg[addr];
	return addr == read_fault ? -EIO : 0;
}
static int bq2560x_update_bits(struct bq2560x_charger_info *info, u8 addr, u8 mask, u8 v)
{
	assert((addr == 0 && mask == 31) || (addr == 2 && mask == 63) ||
	       (addr == 6 && mask == 15));
	writes++;
	if (addr == fail_reg)
		return -EIO;
	reg[addr] = (reg[addr] & ~mask) | v;
	return 0;
}
static int sprd_tcpm_update_sink_capabilities(struct sprd_tcpm_port *port,
					     u32 *pdo, int n, int mw)
{
	assert(port == &p && !port->lock && n == 1);
	assert(*pdo == SPRD_PDO_FIXED(5000, mw / 5, 0));
	assert(mw == 15000 || mw == 10000);
	calls++;
	if (reject)
		return -EIO;
	p.snk_pdo[0] = *pdo;
	p.operating_snk_mw = mw;
	p.state = 0;
	return 0;
}
#include "u30air_power.h"

static void reset(void)
{
	assert(!refs && !i.power_lock && !p.lock);
	chip.addr = 0x6b;
	i = (struct bq2560x_charger_info){ .client = &chip, .name = "bq25601",
		.init_finished = 1, .u30_board = true, .limit = 1 };
	p = (struct sprd_tcpm_port){ .psy = &pd, .usb_type = POWER_SUPPLY_USB_TYPE_PD, .attached = 1, .vbus_present = 1,
		.vbus_charge = 1, .pd_capable = 1, .explicit_contract = 1,
		.supply_voltage = 5000, .nr_source_caps = 1, .source_caps = { U30_PDO },
		.nr_snk_default_pdo = 1, .snk_default_pdo = { U30_PDO },
		.nr_snk_pdo = 1, .snk_pdo = { U30_PDO }, .current_limit = 3000,
		.state = SNK_READY, .operating_snk_mw = 10000 };
	memcpy(props, (int[]){1,1,250,3800000,5000000}, sizeof(props));
	memcpy(reg, (u8[]){0x49,0x10,0xa2,0,0,0,0,0,0x14,0,0x80,0}, sizeof(reg));
	calls = writes = reject = jiffies = 0;
	bad_prop = fail_reg = read_fault = -1;
}
static int store(const char *s) { return u30_store(&dev, NULL, s, strlen(s)); }
static void state(const char *s)
{
	char str[64];
	u30_show(&dev, NULL, str);
	assert(!strcmp(s, str) && !refs && !i.power_lock && !p.lock);
}
static void tick(void) { jiffies += 250; u30_monitor(&i.u30_work); }
static void fallback(void)
{
	reset();
	p.snk_pdo[0] = SPRD_PDO_FIXED(5000,2000,0);
	p.current_limit = 2000;
}
static void reset_upm(void)
{
	reset();
	i.name = "upm6910h";
	memcpy(reg, (u8[]){0x04,0x9a,0xa2,0x2f,0x70,0x87,0x66,0x40,0x34,0,0xa0,0x14}, sizeof(reg));
}
#define UPM_DENY(change) do { reset_upm(); change; assert(store("1") < 0 && !writes && !calls); state("off\n"); } while (0)
static void test_upm(void)
{
	UPM_DENY(i.name = "upm6910"); UPM_DENY(reg[11] = 0); UPM_DENY(read_fault = 11);
	UPM_DENY(reg[0] = 3); UPM_DENY(reg[1] = 0x10); UPM_DENY(reg[2] = 0x21);
	UPM_DENY(reg[8] = 0x14); UPM_DENY(reg[10] |= 64); UPM_DENY(p.usb_type = 0);
	UPM_DENY(i.u30_input_voted = true); UPM_DENY(i.u30_fcc_voted = true);
	UPM_DENY(p.current_limit = 2000; p.snk_pdo[0] = SPRD_PDO_FIXED(5000,2000,0));
	UPM_DENY(p.explicit_contract = 0); UPM_DENY(p.pps_data.active = 1);
	reset_upm(); assert(store("1") == 1); tick(); state("active\n");
	assert(!calls && reg[0] == 0x1d && reg[2] == 0xb2 &&
	       (reg[6] & 15) == 5 && writes == 3);
	assert(store("0") == 1 && reg[0] == 4 && reg[2] == 0xa2 &&
	       (reg[6] & 15) == 6 && !calls);
	reset_upm(); assert(store("1") == 1); i.u30_lost = 1; tick();
	state("off\n"); assert(reg[0] == 4 && reg[2] == 0xa2);
	reset_upm(); assert(store("1") == 1); p.current_limit = 2000; tick();
	state("off\n"); assert(reg[0] == 4 && reg[2] == 0xa2 && !calls);
	reset_upm(); fail_reg = 2; assert(store("1") < 0 && reg[0] == 4);
	reset_upm(); assert(store("1") == 1); reg[0] = 2; u30_yield(&i); tick();
	state("off\n"); assert(reg[0] == 2 && reg[2] == 0xa2);
	assert(!i.u30_restore_failed);
	reset_upm(); assert(store("1") == 1); fail_reg = 0;
	assert(store("0") < 0); state("rollback_pending\n");
	fail_reg = -1; tick(); state("off\n"); assert(reg[0] == 4);
	UPM_DENY(reg[4] = 0x78); UPM_DENY(reg[6] = 0x67);
	UPM_DENY(props[3] = 4300000); UPM_DENY(props[4] = 4399999);
	reset_upm(); assert(store("1") == 1); fail_reg = 6;
	assert(store("0") < 0 && i.u30_work.scheduled); state("rollback_pending\n");
	assert(store("1") == -EBUSY);
	fail_reg = -1; tick(); state("off\n"); assert(reg[6] == 0x66);
}

static int policy(const char *s)
{
	return u30_policy_store(&dev, NULL, s, strlen(s));
}
static void test_policy(void)
{
	char buf[64];

	reset_upm(); tick(); state("off\n");
	u30_policy_show(&dev, NULL, buf);
	assert(!strcmp(buf, "0 45 42 30\n") && store("auto") < 0 && !writes);
	assert(policy("1 46 42 30") < 0 && policy("1 45 45 30") < 0);
	assert(policy("1 45 42 9") < 0 && policy("1 45 42 601") < 0);
	assert(policy("1 45 42 30 extra") < 0);
	assert(policy("1 45 42 30") > 0);
	tick(); state("off\n"); assert(!writes);
	p.usb_type = POWER_SUPPLY_USB_TYPE_PD_PPS;
	p.pps_data.active = 1; assert(store("auto") < 0 && !writes);
	p.pps_data.active = 0; props[3] = 4260000; props[4] = 4450000;
	assert(store("auto") == 4); tick(); state("active\n");
	props[2] = 450; tick(); state("off\n");
	u30_auto_show(&dev, NULL, buf);
	assert(!strcmp(buf, "cooling\n"));
	props[2] = 421; assert(store("auto") < 0 && store("1") < 0);
	assert(policy("1 45 42 60") > 0 && store("auto") < 0);
	props[2] = 420; assert(store("auto") == 4); state("active\n");
	assert(store("0") == 1 && store("auto") < 0);
	atomic_set(&i.u30_paused, 0); /* USB detach clears the manual veto */
	i.limit = 0; assert(store("auto") < 0);
	i.limit = 1; assert(store("auto") == 4);
	assert(policy("0 45 42 30") > 0 && store("auto") < 0); state("off\n");
	assert(policy("1 44 41 10") > 0);
	props[2] = 440; assert(store("auto") < 0);
	props[2] = 415; assert(store("auto") < 0);
	props[2] = 410; assert(store("auto") == 4);
	i.u30_input_voted = true; u30_yield(&i); tick(); state("off\n");
	assert(store("auto") < 0);
	reset(); assert(policy("1 45 42 30") < 0 && store("auto") < 0);
}
#define DENY(change) do { reset(); change; assert(store("1") < 0 && !writes && !calls); state("off\n"); } while (0)
#define DROP(change) do { reset(); assert(store("1") == 1); change; tick(); state("off\n"); assert(reg[0] == 0x49 && reg[2] == 0xa2); } while (0)
static void test_dcp(void)
{
	char buf[64];

	reset_upm();
	i.usb_phy = &phy;
	i.limit = 2000;
	p.pd_capable = p.explicit_contract = p.current_limit = 0;
	p.state = 0;
	reg[0] = 9;
	assert(policy("1 45 42 30") > 0);
	assert(store("auto_dcp") < 0 && !writes);
	phy.chg_type = DCP_TYPE;
	assert(store("auto_dcp") < 0 && !writes);
	p.state = SNK_READY;
	u30_auto_show(&dev, NULL, buf);
	assert(!strcmp(buf, "dcp_ready\n"));
	assert(store("1") < 0 && store("auto") < 0 && !writes);
	i.limit = 1500;
	assert(store("auto_dcp") < 0 && !writes);
	i.limit = 2000;
	i.u30_input_voted = true;
	assert(store("auto_dcp") < 0 && !writes);
	i.u30_input_voted = false;
	p.vbus_source = 1;
	assert(store("auto_dcp") < 0 && !writes);
	p.vbus_source = 0;
	assert(store("auto_dcp") == 8);
	tick(); state("dcp\n");
	assert(reg[0] == 19 && writes == 1 && !calls);
	i.u30_lost = 1;
	tick(); state("off\n");
	assert(reg[0] == 9);
	reg[0] = 4;
	assert(store("auto_dcp") == 8);
	props[2] = 450;
	tick(); state("off\n");
	assert(reg[0] == 4);
	props[2] = 420;
	assert(store("auto_dcp") == 8);
	reg[0] = 2;
	i.u30_input_restore = 0;
	u30_yield(&i); tick(); state("off\n");
	assert(reg[0] == 2 && !calls);
	reg[0] = 9;
	assert(store("auto_dcp") == 8);
	phy.chg_type = 0;
	tick(); state("off\n");
	assert(reg[0] == 9);
	phy.chg_type = DCP_TYPE;
	assert(store("auto_dcp") == 8);
	assert(store("0") == 1 && reg[0] == 9);
	assert(store("auto_dcp") < 0);
}

int main(void)
{
	test_upm();
	test_dcp();
	test_policy();
	reset();
	state("off\n");
	assert(attr_mode_u30air_3a == 0600 && !i.u30_work.scheduled && store("2") < 0 && !writes);
	assert(store("1") == 1 && reg[0] == 0x5d && reg[2] == 0xb2);
	state("active\n");
	tick();
	assert(store("1") == -EBUSY && !calls && writes == 2);
	assert(store("0") == 1 && reg[0] == 0x49 && reg[2] == 0xa2);
	DENY(i.u30_board = false); DENY(chip.addr = 0x1a); DENY(i.name = "upm6910h");
	DENY(i.hw_mode = 1); DENY(i.limit = 0); DENY(i.otg_enable = 1);
	DENY(i.suspended = 1); DENY(p.explicit_contract = 0); DENY(p.pps_data.active = 1);
	DENY(p.supply_voltage = 9000); DENY(p.pwr_role = 1); DENY(p.current_limit = 1500);
	DENY(p.source_caps[0] = SPRD_PDO_FIXED(5000,2000,0)); DENY(p.state = 0);
	DENY(p.nr_snk_default_pdo = 0); DENY(p.nr_source_caps = 0);
	DENY(props[0] = 0); DENY(props[1] = 0); DENY(props[2] = 149); DENY(props[2] = 450);
	DENY(props[3] = 4250000); DENY(props[4] = 4749999); DENY(props[4] = 6000000);
	for (int n = 0; n < 5; n++) DENY(bad_prop = n);
	DENY(reg[0] |= 128); DENY(reg[0] = 4); DENY(reg[2] = 20); DENY(reg[9] = 1);
	DENY(reg[8] |= 2); DENY(reg[10] |= 64); DENY(reg[1] |= 32);
	DENY(i.u30_fcc_voted = true); DENY(i.u30_input_voted = true); DENY(read_fault = 2);
	DROP(i.u30_lost = 1); DROP(props[2] = 451); DROP(p.attached = 0);
	DROP(p.current_limit = 2000); DROP(reg[9] = 1); DROP(p.pps_data.active = 1);
	reset(); fail_reg = 2;
	assert(store("1") < 0 && reg[0] == 0x49); state("off\n");
	reset(); assert(store("1") == 1); fail_reg = 2;
	assert(store("0") < 0 && reg[0] == 0x49); state("rollback_pending\n");
	fail_reg = -1; tick(); state("off\n"); assert(reg[2] == 0xa2);
	reset(); assert(store("1") == 1); reg[2] = 10; u30_yield(&i); tick();
	assert(reg[2] == 10 && reg[0] == 0x49); state("off\n");
	fallback(); reg[10] |= 64; assert(store("1") < 0 && !calls && !writes);
	fallback(); assert(store("1") == 1); jiffies = 3001;
	p.state = SNK_READY; p.current_limit = 3000; tick(); state("off\n"); assert(!writes);
	fallback(); reject = 1; assert(store("1") < 0 && !writes); state("off\n");
	fallback(); assert(store("1") == 1 && !writes); state("negotiating\n");
	for (int n = 0; n < 12; n++) tick();
	assert(!writes && calls == 2 && p.operating_snk_mw == 10000); state("off\n");
	fallback(); assert(store("1") == 1); i.u30_lost = 1; tick();
	assert(!writes && calls == 1); state("off\n");
	fallback(); i.name = "sgm41511"; assert(store("1") == 1); tick();
	assert(!writes && calls == 1); p.state = SNK_READY; p.current_limit = 3000;
	tick(); state("active\n"); assert(writes == 2);
	u30_quiesce(&i); assert(calls == 2 && !i.u30_work.scheduled); state("off\n");
	puts("U30 5.4 power policy tests passed");
}
