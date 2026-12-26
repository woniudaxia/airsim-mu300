# U30 Air · OpenWrt 5.4.254 的 5 V / 3 A 充电候选

这是单独构建的实验性 SQC 驱动，默认关闭。仅面向 `5.4.254-gb50db5b6224c` 的 U30 Air，
普通 APK 只安装管理界面和检查服务。启动内存盘里的驱动需要单独适配，不自动刷写或切换内核。
不要把本地归档当成已签名的系统更新或直接写入分区。

## 适配依据

- [固定中兴源码](https://github.com/Enceka/android_kernel_zte_ums9620_mifi_u30air/tree/b50db5b6224c11db42a246e8fcdaad1e1d59f478)
  的 `arch/arm64/boot/dts/sprd/bougain/zte_charger_bougain.dtsi` 给出固定 5 V / 3 A
  Sink PDO、电池 3 A 上限和 4.3 V 电压上限。可使用声明 PPS 能力的充电器，实际供电必须为固定合同。
- `drivers/power/supply/sprd_fchg_extcon.c` 拿不到电源能力时只给 5 V / 2 A。
  `drivers/usb/typec/tcpm/sprd_tcpm.c` 负责协商及 PS_RDY 后更新当前合同。
  保留原 PD 驱动，调用其导出的 `sprd_tcpm_update_sink_capabilities`。原启动顺序在
  `sqc_bq2560x` 前加载 `sprd_tcpm`，后者成为显式模块依赖。
- `drivers/vendor/common/sqc_v8/sqc_bq2560x.c` 的常规 power_supply 写接口在
  CONFIG_VENDOR_SQC_CHARGER 下会提前返回。补丁在该驱动内使用掩码写及读回，
  不改充电终止电压、充电使能、温控、OTG 寄存器或电源角色。
  [BQ25601 手册](https://www.ti.com/lit/ds/symlink/bq25601.pdf) 和
  [SGM41511 手册](https://www.sg-micro.com/rect/assets/d5875e35-e037-4d49-9050-ad61cb59692c/SGM41511.pdf)
  的 REG02 默认值为 2040 mA，步长 60 mA。芯片额定值不能单独证明整机可持续运行在该电流。

## 适配范围与保护

本次在 [StarryGuli 的 PR #10](https://github.com/kai-wu-cortex/airsim-mu300/pull/10) 上调整。
PR 原作者报告在一台 UPM6910H 上完成供电与灯光测试。本仓库合入的版本有以下差异，需另行实测。

- 充电器必须是设备树匹配的 U30 Air 主充电器（0x6b）。旧固件缺少机型文件时核对专用设备树。
  已存在但不匹配的机型标识会阻止写入。未识别的驱动只显示读数。
- 仅 UPM6910H 新版驱动开放自动策略。保留原版型号、芯片 ID、快充阶段、寄存器及 SQC 限流检查。
  启动前核对原厂输入 500 mA、充电 2040 mA、恒压寄存器和 VINDPM 档位。
  固定合同要求 TCPM 处于 SNK_READY，显式合同为 5 V / 3 A，源端与设备的固定 PDO 均支持 3 A。
  上报 PD_PPS 时，固定合同的 online 为 1，活动 PPS 的 online 为 2。内核另查 pps_data.active。
- UPM6910H 在电池电压达到 4.30 V 时退出，保留设备树的上限。带载 VBUS 要求 4.40–5.25 V。
  仅在已识别的 4.50 V 档位下临时调节 VINDPM 至 4.40 V，写入和恢复均核对回读。
  不改恒压寄存器。其他芯片沿用电池 3.30 至不足 4.25 V、VBUS 4.75–5.25 V 和 40°C 暂停。
- BQ25601 与 SGM41511 只提供原有手动入口。仅在匹配原厂固定 5 V / 2 A 回退配置时
  可申请一次 15 W，最多等 3 秒。UPM6910H 不从 2 A 主动协商升流。
- 所有路径检查电池在位、健康和 15°C 下限。驱动每 250 ms 检查合同、温度、输入状态、故障及原厂限流。
  退出仅恢复本扩展修改且尚未被接管的字段。回退失败显示 `rollback_pending`，继续重试回退并阻止新申请。

## LuCI 首页与后台策略

「充电与供电」位于状态看板的「启动服务」下方。手机充放电功率由电池电压、电流计算。
端口合同的 3 A 表示上限，不代表实际电池电流。

- `u30air_3a` 的 1 和 0 控制本次连接。手动关闭后，本次连接不再自动申请。拔线后可按保存的设置重新检查。
  旧版驱动继续支持原有手动开关。温控暂停后，手动和自动请求都要等温度降至恢复值。
- `u30air_policy` 接收四个整数 `AUTO STOP_C RESUME_C RETRY_S`，默认 `0 45 42 30`。
  暂停范围 40–45°C，恢复范围从 30°C 到低于暂停温度，间隔 10–600 秒。
  关闭自动并保存会同时撤销当前升流。单独打开自动开关需确认后保存。
- 后台通过 `power_policy_set` 写驱动、回读、原子保存到 `/etc/airsim-power.conf`。
  保存失败时尝试恢复旧参数，用户关闭时不会重新开启自动模式。启动时严格解析四个字段，不执行配置文件。
- `u30-power-policy` 由 procd 管理，独立于通话服务。驱动启动和 USB 通知都不会自行升流。
  后台读取 `u30air_auto`，只有持久化参数与驱动一致、固定合同成立或驱动报告 DCP 候选时才进入空闲检查。
  每次自动申请与手动开启共用维护锁、更新锁、基带、音频与短信检查。驱动收到 `auto` 或 `auto_dcp` 后再次检查本次连接和硬件状态。
- LED 复用固件的 `mu300-led settings` 和 `mu300-led set`。仅开放 U30 Air 的网络灯、Wi-Fi 灯、电池灯、
  电池灯亮度、亮灯超时、开机灯和过温灯光模式。关闭过温灯光需另外确认，不改系统的热保护。

## 非 PD 专用充电口（实验性）

仅限 UPM6910H 自动策略。手动开启仍只申请 PD，关闭可撤销两种模式。
请仅在已确认支持 5 V / 2 A 的专用电源和线缆上使用 DCP。DCP 标识和 PHY 上限
不能证明电源可持续输出 2 A。已有自动策略在更新驱动和后台后也会检查 DCP。

- 识别期间的未知或 SDP 状态保持原样。后台按已保存的间隔复查，驱动要求
  DCP、PHY 限额至少 2000 mA、SNK_READY、无 PD 合同且无角色切换。
- 仅将未被原厂策略接管的 500 mA 或 1 A 输入上限改为 2 A。不修改电池充电电流、
  VINDPM 或 PD 能力。状态 `dcp` 表示输入限流生效，实际功率需另测。
- 失去 DCP、过热、拔线或停止时，仅在限流仍为本次写入值时恢复原值。
  最终组合仍需验证弱电源、带载温升、实测输入功率和拔插回退。

## 离线构建

按仓库 `packaging/openwrt-audio/build-kernel.sh` 在隔离 Linux 环境准备只读源码、
原系统配置与完整 `openwrt-Module.symvers`。原料版本见 `third_party/recovery.lock.json`。
基线配置规范化 SHA-256 为 `1057cb97e0d2d7f26816e8bf7841faac1153833a01d4893cdc196b75ae6356b3`。
只在临时目录叠加原版 `u30air.fragment` 来构建外部模块。需要 LLVM 12、
内核构建工具、Python 3 和 lz4。使用临时容器，所有参数传绝对路径。

```sh
set -eu
recipe="$PWD/contrib/airsim-mu300-5.4-power"
bash "$recipe/compile.sh" /build/zte-u30air /build/out-linux/.config \
  /linux-reference/kernel/u30air.fragment /out /evidence/openwrt-Module.symvers
python3 "$recipe/bundle.py" /inputs/modules.tar.gz /out /out/u30air-5.4.254-pd3a-offline.tar.gz
```

构建先运行 `test.c` 模拟电池、TCPM 和寄存器，调用实际控制代码。再用 Kbuild 生成
U30 专用依赖的导出符号，拒绝与基线冲突的 CRC。打包核对原版归档哈希、架构、
vermagic 和全部导入符号版本。仅更新 modules-u30air 下的充电模块、启动内存盘内同名模块
和内存盘摘要。回读时将内存盘充电模块换回原件，要求逐字节还原原版 CPIO。
保留原版 Image、init、设备分段、通用模块与其他机型内容。

### 旧版单段启动镜像

本次测试机 5.4 启动内存盘的 `init` 与通用段不同，且没有通用段中的 `etc/mu300-trial-guard`。
不可直接套用整个通用段。已离线验证只含 `linux-modules/u30air/sqc_bq2560x.ko` 的
附加段能保留现有文件，且模块顺序中 sprd_tcpm 先于充电驱动。离线校验不包含引导验证。
备份和附加段都不能直接写入分区。

## R31 旧驱动的实机启动记录与待测项

2026-12-18 在一台 U30 Air（UPM6910H，OpenWrt v2026.10.30.1）上通过系统更新器
安装仅增加充电模块的附加段。启动分区读回确认原内核 Image、原始内存盘和其余模块均未变。
重启后系统确认启动成功，充电模块和 TCPM 为 live，LuCI 返回 `supported=true`、`state=off`。
默认关闭时 REG00、REG02 与安装前相同。未操作升流开关，固定 5 V / 3 A 合同在安装前已存在。
实际 3 A 能力、温升与退出回退仍待验证，其他芯片未做实机验证。

先只读核对型号、内核配置、DT、电池、充电芯片、TCPM 和原启动介质，确保可恢复原版。
设备端变更和重启需另行安排。实测应先确认默认行为不变，再用可测量合同的合规供电设备，
核对固定 5 V 合同、输入电流、电池电流、温升、拔线回退、弱电源拒绝和休眠恢复。
出现异常或 rollback_pending 持续时停止测试并断开充电电源。离线测试不证明真机供电能力。
