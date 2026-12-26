'use strict';
'require baseclass';
'require poll';
'require view.airsim.ui as ui';
'require view.airsim.device as device';
'require view.airsim.appearance as appearance';

function readPower(){
 return device.read('power_3a').catch(function(){return {reason:'无法读取充电状态，请检查插件版本和设备连接。'};});
}
function measurement(value,scale,digits,unit){
 return Number.isInteger(value)?(value/scale).toFixed(digits)+' '+unit:'—';
}
return baseclass.extend({
 render:function(){
  var service=null,data={reason:'正在读取充电状态…'},policy=null,led=null,busy=false,policyBusy=false,ledBusy=false,reading=false,disposed=false,revision=0;
  var labels={dcp:'DCP 已生效 · 输入上限 2 A',off:'已暂停或关闭',negotiating:'正在协商，尚未升流',active:'已生效 · 上限 3 A',rollback_pending:'正在回退，降流尚未确认'};
  var toggle=E('input',{type:'checkbox',change:change});
  var hint=E('p',{'class':'as-caption'});
  var notice=E('p',{'class':'as-caption','role':'status','aria-live':'polite'});
  var reload=device.action('刷新充电状态',function(){
   if(!reading&&!busy&&!policyBusy&&!ledBusy)return Promise.all([refresh(true),readPolicy(),readLED()]);
  });
  var autoPolicy=E('input',{type:'checkbox'});
  var stopC=device.input('number');stopC.min='40';stopC.max='45';stopC.step='1';
  var resumeC=device.input('number');resumeC.min='30';resumeC.max='44';resumeC.step='1';
  var retryS=device.input('number');retryS.min='10';retryS.max='600';retryS.step='1';
  var savePolicy=device.action('保存充电参数',function(){return writePolicy();});
  var policyNotice=E('p',{'class':'as-caption','role':'status','aria-live':'polite'});
  var ledTimeout=device.input('number');ledTimeout.min='0';ledTimeout.max='86400';ledTimeout.step='1';
  var ledNetwork=E('input',{type:'checkbox'});
  var ledWifi=E('input',{type:'checkbox'});
  var ledBattery=E('input',{type:'checkbox'});
  var ledBoot=E('input',{type:'checkbox'});
  var ledBrightness=device.input('number');ledBrightness.min='1';ledBrightness.max='100';ledBrightness.step='1';
  var ledThermal=device.select([['siren','警笛循环'],['blink','红灯闪烁'],['off','关闭热警报灯']]);
  var resetTimeout=device.action('恢复默认超时',function(){return setLED('timeout','default');});
  var ledNotice=E('p',{'class':'as-caption','role':'status','aria-live':'polite'});
  var values={};
  function row(key,label){
   values[key]=E('dd');
   return E('div',{'class':'as-row'},[E('dt',{},label),values[key]]);
  }
  var details=E('dl',{},[
   row('state','驱动状态'),
   row('policy','自动策略'),
   row('limit','端口合同 / 上限'),
   row('battery','电池电流'),
   row('battery_voltage','电池电压'),
   row('power','电池充放电功率'),
   row('temp','电池温度')
  ]);
  function paint(){
   var known=data.supported===true&&Object.prototype.hasOwnProperty.call(labels,data.state);
   var stopped=service&&service.running===false&&service.service_alive===false;
   var calls=service&&service.calls;
   var idle=service&&service.running===true&&calls&&calls.available===true&&
    Array.isArray(calls.calls)&&calls.calls.length===0&&service.audio&&service.audio.active===false;
   var canStart=stopped||idle;
   toggle.checked=known&&data.state!=='off';
   toggle.disabled=disposed||busy||policyBusy||!known||(!toggle.checked&&!canStart);
   reload.disabled=disposed||busy||reading||ledBusy||policyBusy;
   [autoPolicy,stopC,resumeC,retryS,savePolicy].forEach(function(node){
    node.disabled=disposed||busy||policyBusy||!policy;
   });
   [ledTimeout,ledNetwork,ledWifi,ledBattery,ledBoot,ledBrightness,ledThermal,resetTimeout]
    .forEach(function(node){node.disabled=disposed||ledBusy||!led;});
   values.state.textContent=known?labels[data.state]:'不可用';
   values.policy.textContent=policy?
    (policy.auto===1?'自动':'关闭')+' · '+policy.stop_c+'°C 暂停 / '+
    policy.resume_c+'°C 恢复 · '+policy.retry_s+' 秒检查':'不可用';
   values.limit.textContent=data.fixed_online===true?measurement(data.contract_uv,1e6,2,'V')+' / '+measurement(data.contract_ua,1e6,2,'A'):'—';
   values.battery.textContent=measurement(data.battery_ua,1000,0,'mA');
   values.battery_voltage.textContent=measurement(data.battery_uv,1e6,2,'V');
   values.power.textContent=Number.isInteger(data.battery_uv)&&Number.isInteger(data.battery_ua)?measurement(data.battery_uv*data.battery_ua,1e12,2,'W'):'—';
   values.temp.textContent=measurement(data.temp_decic,10,1,'°C');
   hint.textContent=!known?(data.reason||'充电状态未知，请刷新后再操作。'):
    data.state==='rollback_pending'?'若回退持续，请断开充电电源。':
    data.state==='off'&&!canStart?'当前通话或音频占用中；请等待空闲后再手动启用。':
    data.state==='off'&&data.auto_state==='paused'?'本次连接已手动关闭，自动策略需重新插线才会恢复。':
    data.state==='off'&&(data.auto_state==='cooling'||data.auto_state==='dcp_cooling')?'等待降至恢复温度后复查。':
    data.state==='off'&&policy&&policy.auto===1?'已开启自动复查，需符合条件的 PD 或 DCP 电源，且通话、媒体和短信均空闲。':
    data.state==='off'?'当前未升流。手动开关仅对本次连接有效。':
    data.state==='dcp'?'DCP 输入限流已生效。实际输入电流取决于电源与负载。':
    data.state==='negotiating'?'正在协商固定 5 V / 3 A，通常会自动完成。':
    '固定 5 V / 3 A，输入上限 15 W；电池功率已扣除设备负载。';
  }
  async function refresh(manual){
   if(disposed||busy||reading)return;
   var id=revision;
   reading=true;reload.disabled=true;
   try{
    var result=await readPower();
    if(id!==revision)return;
    var previous=data.state;
    data=result;
    if(manual)notice.textContent='';
    if(data.state==='dcp'||previous==='dcp')notice.textContent='';
    else if(previous==='off'&&data.state==='active')
     notice.textContent='快充已生效。';
    else if((previous==='negotiating'||previous==='active')&&data.state==='off')
     notice.textContent='驱动已暂停 3A 快充。';
   }finally{reading=false;paint();}
  }
  async function change(){
   var enable=toggle.checked;
   paint();
   if(toggle.disabled||enable===toggle.checked)return;
   if(enable&&!window.confirm('为本次连接立即启用固定 5 V / 3 A。请确认使用支持 5 V / 3 A 的电源和线缆。继续吗？'))return;
   revision++;busy=true;paint();notice.textContent=enable?'正在申请…':'正在退出…';
   try{
    var result=await device.write('power_3a_set',{mode:enable?'on':'off'});
    if(result.supported!==true||!(enable?['active','negotiating']:['off','rollback_pending']).includes(result.state))
     throw Error('驱动未确认目标状态');
    data=result;
    notice.textContent=enable?'':data.state==='off'?'本次连接已关闭快充。':'正在回退，请等待驱动确认。';
   }catch(e){
    notice.textContent=(e.message||'操作结果未知')+'。已重新读取状态。';
    data=await readPower();
   }finally{busy=false;paint();}
  }
  function policyValues(){
   return {
    auto:autoPolicy.checked?1:0,
    stop_c:Number(stopC.value),
    resume_c:Number(resumeC.value),
    retry_s:Number(retryS.value)
   };
  }
  function showPolicy(result){
   policy=result;
   autoPolicy.checked=result.auto===1;
   stopC.value=String(result.stop_c);
   resumeC.value=String(result.resume_c);
   retryS.value=String(result.retry_s);
   paint();
  }
  async function readPolicy(){
   if(disposed||policyBusy)return;
   policyBusy=true;paint();
   try{
    var result=await device.read('power_policy');
    if(result.supported!==true||![0,1].includes(result.auto))
     throw Error(result.reason||'当前驱动不支持可调参数。');
    policyNotice.textContent='';showPolicy(result);
   }catch(e){
    policy=null;savePolicy.disabled=true;
    policyNotice.textContent=e.message||'无法读取充电参数。';
   }finally{policyBusy=false;paint();}
  }
  async function writePolicy(){
   if(disposed||busy||policyBusy||!policy)return;
   var values=policyValues();
   if(!Number.isInteger(values.stop_c)||values.stop_c<40||values.stop_c>45||
      !Number.isInteger(values.resume_c)||values.resume_c<30||
      values.resume_c>=values.stop_c||!Number.isInteger(values.retry_s)||
      values.retry_s<10||values.retry_s>600){
    policyNotice.textContent='请输入有效范围，且恢复温度必须低于暂停温度。';return;
   }
   if(values.auto===1&&policy.auto!==1&&!window.confirm('开启后，设备会在重启、重新接电及保护恢复后自动检查并尝试快充。请确认电源和线缆支持 PD 5 V / 3 A 或专用充电口 DCP 5 V / 2 A。'))return;
   policyBusy=true;paint();policyNotice.textContent='正在保存…';
   try{
    var result=await device.write('power_policy_set',values);
    if(result.supported!==true||Object.keys(values).some(function(k){return result[k]!==values[k];}))
     throw Error('未确认保存结果，请刷新状态。');
    showPolicy(result);
    policyNotice.textContent='参数已保存，实际升流请查看驱动状态。';
   }catch(e){
    policyNotice.textContent=e.message||'参数未确认，请刷新状态。';
   }finally{
    policyBusy=false;paint();
   }
  }
  function showLED(result){
   led=result;
   ledTimeout.value=String(result.timeout);
   ledNetwork.checked=result.network===true;
   ledWifi.checked=result.wifi===true;
   ledBattery.checked=result.battery===true;
   ledBoot.checked=result.boot===true;
   ledBrightness.value=String(result.battery_brightness||100);
   ledThermal.value=result.thermal||'siren';
   paint();
  }
  async function readLED(){
   if(disposed||ledBusy)return;
   ledBusy=true;paint();
   try{
    var result=await device.read('u30_led');
    if(result.device!=='u30air')throw Error('未识别 U30 Air 指示灯。');
    ledNotice.textContent='';showLED(result);
   }catch(e){
    led=null;ledNotice.textContent=e.message||'无法读取指示灯设置。';
   }finally{ledBusy=false;paint();}
  }
  async function setLED(key,value){
   if(disposed||ledBusy||!led)return;
   if(key==='thermal'&&value==='off'&&!window.confirm('关闭过温报警灯后将没有灯光提示，系统温控仍会运行。继续吗？')){showLED(led);return;}
   ledBusy=true;paint();ledNotice.textContent='正在保存…';
   try{
    var result=await device.write('u30_led_set',{key:key,value:String(value)});
    if(result.device!=='u30air'||(value==='default'?result.timeout_default!==true:
     String(typeof result[key]==='boolean'?Number(result[key]):result[key])!==String(value)))throw Error('指示灯设置回读不一致。');
    showLED(result);ledNotice.textContent='已保存。';
   }catch(e){
    showLED(led);ledNotice.textContent=e.message||'设置未确认，请刷新后重试。';
   }finally{
    ledBusy=false;paint();
   }
  }
  ledTimeout.addEventListener('change',function(){return setLED('timeout',String(ledTimeout.value));});
  ledNetwork.addEventListener('change',function(){return setLED('network',ledNetwork.checked?'1':'0');});
  ledWifi.addEventListener('change',function(){return setLED('wifi',ledWifi.checked?'1':'0');});
  ledBattery.addEventListener('change',function(){return setLED('battery',ledBattery.checked?'1':'0');});
  ledBoot.addEventListener('change',function(){return setLED('boot',ledBoot.checked?'1':'0');});
  ledBrightness.addEventListener('change',function(){return setLED('battery_brightness',String(ledBrightness.value));});
  ledThermal.addEventListener('change',function(){return setLED('thermal',ledThermal.value);});
  var card=ui.card('充电与供电',[
   appearance.switchField('快充（当前连接）',toggle),
   E('p',{'class':'as-caption'},'手动开启仅申请 PD 5 V / 3 A。新版驱动自动模式另支持 DCP 最高 2 A。电池功率由实测电压和电流计算。'),
   details,hint,E('div',{'class':'as-buttons'},[reload]),notice,
   E('hr',{}),
   E('p',{'class':'as-caption'},'自动快充默认关闭。关闭自动策略并保存会同时退出本次快充。'),
   appearance.switchField('自动快充（重启后保留）',autoPolicy),
   device.field('暂停温度（°C，40–45）',stopC),
   device.field('恢复温度（°C，30–暂停温度以下）',resumeC),
   device.field('恢复检查间隔（秒，10–600）',retryS),
   E('div',{'class':'as-buttons'},[savePolicy]),policyNotice,
   E('hr',{}),
   E('p',{'class':'as-caption'},'指示灯设置直接调用原项目的 mu300-led 配置，保存后会立即刷新。电池亮度仅作用于可调光的电池灯。'),
   ledNotice,
   device.field('指示灯亮灯超时（秒，0 为常亮）',ledTimeout),
   E('div',{'class':'as-buttons'},[resetTimeout]),
   appearance.switchField('网络灯',ledNetwork),
   appearance.switchField('Wi-Fi 灯',ledWifi),
   appearance.switchField('电池灯',ledBattery),
   device.field('电池灯亮度（1–100）',ledBrightness),
   appearance.switchField('开机彩灯（LED_BOOT）',ledBoot),
   device.field('过温报警灯',ledThermal)
  ]);
  function refreshPoll(){return refresh(false);}
  card.updateService=function(state){service=state;paint();};
  card.airsimDispose=function(){disposed=true;revision++;poll.remove(refreshPoll);};
  paint();
  // A slow or missing charger must not hold up the native dashboard.
  refreshPoll();
  poll.add(refreshPoll,3);
  readPolicy();
  readLED();
  return card;
 }
});
