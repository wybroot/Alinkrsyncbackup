"use strict";

let diagnosticFilter="",diagnosticCursors=[];
const diagnosticModes={auto:"自动本机巡检","auto-connections":"自动本机与连接巡检",local:"手动本机巡检",connections:"本机与连接巡检"};
const diagnosticStates={failed:"异常",warning:"需关注",unknown:"未确认",ok:"通过"};
const diagnosticGroups={system:"系统",capacity:"容量",source:"来源",target:"目标池"};

function diagnosticNotice(kind){
 for(const group of ["system","target","source"]){
  const prefix="diagnostic-"+group+"-";
  if(kind.startsWith(prefix))return diagnosticGroups[group]+"巡检 · "+kind.slice(prefix.length);
 }
 return "";
}

function diagnosticHistory(report){
 const rows=(report.History||[]).map(r=>[
  "#"+esc(r.id)+"<small>"+esc(diagnosticModes[r.mode])+"</small>",
  esc(r.actor),when(r.started)+"<small>结束 "+when(r.ended)+"</small>",esc(r.total),
  Number(r.failed)?'<strong class="bad">'+esc(r.failed)+'</strong>':"0",
  esc(r.changed)+"<small>其中恢复 "+esc(r.recovered)+" 项</small>",button("diagnostic-detail","查看对比",r.id)
 ]);
 const pager='<div class="pager">'+(diagnosticCursors.length?button("diagnostic-prev","上一页"):"")+
  (report.Next?button("diagnostic-next","下一页",report.Next):"")+"</div>";
 return table("巡检历史",["编号 / 范围","发起人","开始时间","检查项","异常","状态变化","详情"],rows,"暂无已完成的巡检")+pager+
  '<p class="hint">每项与上次实际检查结果对比。来源和目标池修复后，需重新检查连接才能解除告警。</p>';
}

function diagnosticComparison(rows){
 return table("逐项对比",["检查项","上次","本次","结果","检查时间","处理建议"],rows.map(r=>{
  const recovered=r.previous==="failed"&&r.state==="ok";
  const change=recovered?"已恢复":r.previous&&r.previous!==r.state?"有变化":"";
  return [esc(r.name)+"<small>"+esc(diagnosticGroups[r.group])+"</small>",
   esc(diagnosticStates[r.previous]||"首次检查"),
   esc(diagnosticStates[r.state])+(change?'<small class="tag '+(recovered?"succeeded":r.state==="failed"?"failed":"")+'">'+change+"</small>":""),
   esc(r.message),when(r.checked),esc(r.advice||"—")];
 }));
}

const diagnosticFields=[
 ["LocalMinutes","本机间隔（分钟）",5,1440],
 ["ConnectionMinutes","连接间隔（分钟）",0,10080],
 ["Failures","连续失败告警次数",1,10],
 ["KeepDays","历史保留（天）",0,3650]
];

function groupInterval(n){
 return n===-1?"继承全局":n===0?"仅手动":"每 "+esc(n)+" 分钟";
}

function windowTasks(w){
 return ["巡检与巡检通知",w?.Backups?"来源备份":"",w?.Copies?"目标池复制与复检":"",w?.Drills?"恢复演练":""].filter(Boolean).join("、");
}
function windowFrequency(w){
 return w?.Repeat==="weekly"?"每周":w?.Repeat==="monthly"?"每月":"一次性";
}
function calendarHTML(v){
 const conflict=v.Entries.filter(e=>e.Impacts.some(i=>i.First)).length;
 const ranges=[7,30,90].map(n=>button("diagnostic-calendar",n+" 天",String(n),v.Days===n?"primary":"")).join("");
 const entries=v.Entries.map(e=>{
  const timed=e.Impacts.filter(i=>i.First).length;
  const possible=e.Impacts.length-timed;
  const badges=(e.Start<=v.At?'<span class="tag">维护中</span> ':"")+
   (e.Overlaps?'<span class="tag risk-warning">与 '+e.Overlaps+' 个窗口重叠</span> ':"")+
   (timed?'<span class="tag failed">'+timed+' 项计划冲突</span> ':"")+
   (possible?'<span class="tag risk-warning">'+possible+' 项可能受影响</span>':"");
  const items=e.Impacts.map(i=>[
   esc(i.Task)+(i.Target?"<small>目标池 · "+esc(i.Target)+"</small>":""),
   {backup:"主备份",copy:"复制",drill:i.Target?"副本演练":"主池演练"}[i.Type],
   i.First?when(i.First):"发布后立即复制，时间待定"]);
  const lead=e.Window.LeadMinutes;
  const alert=lead?(e.Start<=v.At?"提醒时段已过":v.At>=e.Start-lead*60?"已进入提醒时段":"预计提醒 "+when(e.Start-lead*60)):"未设提醒";
  return '<details class="maintenanceEntry"><summary><b>'+esc(e.Name)+'</b> · '+windowFrequency(e.Window)+
   '<small>'+when(e.Start)+' 至 '+when(e.End)+'</small>'+badges+'</summary>'+
   '<p>暂停'+windowTasks(e.Window)+'</p><p class="hint">'+alert+' · 分组 ID '+esc(e.Group)+'</p>'+
   table("影响明细",["任务","类型","窗口内首次预计触发"],items,"未发现计划冲突")+'</details>';
 }).join("");
 return '<section id="maintenanceCalendar"><div class="pager">'+ranges+'</div><p>共 '+v.Entries.length+
  ' 个窗口，'+conflict+' 个窗口有计划冲突</p><p class="hint">按浏览器时区显示。点击窗口查看详情。仅估算所选范围内的计划触发时间，任务实际开始时间还取决于队列和前置条件。</p>'+
  (entries||'<p class="empty">所选范围内没有维护计划</p>')+'</section>';
}

async function openMaintenanceCalendar(days){
 const csrf=data.me.CSRF,prior=$("#maintenanceCalendar");
 const v=await api("maintenance-calendar?days="+encodeURIComponent(days));
 if(page!=="diagnostics"||data?.me.Role!=="admin"||data.me.CSRF!==csrf||prior!==$("#maintenanceCalendar"))return;
 if(dialog.open){
  if(!prior)return;
  $("#detail").innerHTML=calendarHTML(v);
  dialog.scrollTop=0;
 }else show("维护日历与影响分析",calendarHTML(v));
}

function diagnosticGroupPanel(v,busy){
 if(!v.Groups)return "";
 const names=new Map(v.Objects.map(o=>[o.kind,diagnosticGroups[o.category]+" · "+o.name]));
 const alerts=v.Groups.filter(g=>g.Window?.LeadMinutes&&g.WindowStart>v.At&&g.WindowStart<=v.At+g.Window.LeadMinutes*60)
  .map(g=>'<p class="alert" role="status">维护预告 · '+esc(g.Name)+" · "+when(g.WindowStart)+" 至 "+when(g.WindowEnd)+" · 暂停"+windowTasks(g.Window)+"</p>").join("");
 const rows=v.Groups.map(g=>{
  const start=g.WindowStart??g.Start,end=g.WindowEnd??g.End;
  const active=start<=v.At&&v.At<end;
  let due=g.Minutes===-1?v.NextConnections:g.Due;
  if(due&&start<=due&&due<end){
   if(g.Minutes>0)due=end;
   else if(v.Policy.ConnectionMinutes){
    const period=v.Policy.ConnectionMinutes*60;
    due+=Math.ceil((end-due)/period)*period;
   }
  }
  const window=g.End?(active?'<strong class="bad">维护中</strong>':v.At<start?"待维护":"已结束")+" · "+windowFrequency(g.Window)+
   "<small>"+when(start)+" 至 "+when(end)+"</small><small>暂停"+windowTasks(g.Window)+"</small>"+
   (g.Window?.LeadMinutes?"<small>提前 "+esc(g.Window.LeadMinutes)+" 分钟提醒</small>":""):"未设置";
  return [esc(g.Name),g.Members.map(k=>esc(names.get(k)||"已移除的成员")).join("<br>"),
   groupInterval(g.Minutes),window,active?"已暂停":when(due),
   busy?"—":button("diagnostic-group","编辑",g.ID)+button("diagnostic-remove","删除",g.ID)];
 });
 return alerts+table("巡检分组与维护窗口",["分组","成员","连接间隔","维护窗口","计划时间","操作"],rows,"未分组的来源与目标池沿用全局策略")+
  '<div class="pager">'+(busy?"":button("diagnostic-group","新建巡检分组"))+'</div>';
}

function maintenanceInput(at){
 if(!at)return "";
 const d=new Date(at*1000);
 return new Date(d.getTime()-d.getTimezoneOffset()*60000).toISOString().slice(0,19);
}

function groupForm(v,g){
 const w=g.Window||{},zone=w.Zone||Intl.DateTimeFormat().resolvedOptions().timeZone||"UTC";
 const taken=new Set(v.Groups.filter(x=>x.ID!==g.ID).flatMap(x=>x.Members));
 const choices=v.Objects.filter(o=>!taken.has(o.kind)).map(o=>
  `<label class="batch-item"><input type="checkbox" name="Member" value="${esc(o.kind)}" ${g.Members.includes(o.kind)?"checked":""}>${esc(diagnosticGroups[o.category])} · ${esc(o.name)}（${esc(o.id)}）</label>`);
 return `<form id="diagnosticGroup">
 <label>分组名称<input name="Name" required maxlength="48" value="${esc(g.Name)}"></label>
 <label>连接巡检方式<select name="Mode">
 <option value="global" ${g.Minutes===-1?"selected":""}>继承全局间隔</option>
 <option value="manual" ${g.Minutes===0?"selected":""}>仅手动检查</option>
 <option value="interval" ${g.Minutes>0?"selected":""}>使用独立间隔</option></select></label>
 <label>独立间隔（分钟）<input type="number" name="Minutes" min="15" max="10080" required value="${esc(g.Minutes>0?g.Minutes:60)}" ${g.Minutes>0?"":"disabled"}></label>
 <p class="hint">独立间隔可设为 15 至 10080 分钟。全局连接关闭时，独立分组仍会定时检查。</p>
 <fieldset><legend>来源和目标池</legend>${choices.join("")||"暂无可用成员"}</fieldset>
 <p class="hint">每个对象可加入一个分组。移出的成员将沿用全局策略。</p>
 <div class="rules"><label>维护开始<input type="datetime-local" step="1" name="Start" value="${maintenanceInput(g.Start)}"></label>
 <label>维护结束<input type="datetime-local" step="1" name="End" value="${maintenanceInput(g.End)}"></label></div>
 <label>重复方式<select name="Repeat">
 <option value="">仅一次</option><option value="weekly" ${w.Repeat==="weekly"?"selected":""}>每周同一星期</option>
 <option value="monthly" ${w.Repeat==="monthly"?"selected":""}>每月同一日</option></select></label>
 <p class="hint">首轮起止时间按浏览器时区输入，后续按 ${esc(zone)} 的当地开始时间和首轮时长重复。缺少对应日期或时间时跳过该次。清空两个时间即可取消维护。</p>
 <label>提前提醒（分钟）<input name="LeadMinutes" type="number" min="0" max="10080" value="${esc(w.LeadMinutes||0)}" required></label>
 <p class="hint">填 0 关闭，最多提前 7 天。提醒发送至全局渠道，包含分组 ID 和时段。未配置渠道时仅在站内展示。</p>
 <fieldset><legend>维护期间额外暂停的任务</legend>
 <label class="batch-item"><input type="checkbox" name="Backups" ${w.Backups?"checked":""}>来源主备份</label>
 <label class="batch-item"><input type="checkbox" name="Copies" ${w.Copies?"checked":""}>目标池复制及副本复检</label>
 <label class="batch-item"><input type="checkbox" name="Drills" ${w.Drills?"checked":""}>来源主池演练及目标池副本演练</label>
 </fieldset>
 <p class="hint">巡检及相关通知在维护期间自动暂停。已运行的任务继续执行，选中的新任务排队等待。来源维护不影响已备份版本的复制。</p>
 <button class="primary">保存分组</button></form>`;
}

function groupValues(form,g){
 const f=form.elements,Name=f.Name.value.trim();
 const Minutes=f.Mode.value==="global"?-1:f.Mode.value==="manual"?0:Number(f.Minutes.value);
 const Members=Array.from(form.querySelectorAll('input[name="Member"]:checked'),x=>x.value);
 if(!Name||!Members.length)throw Error("请填写名称并选择成员");
 if(f.Mode.value==="interval"&&(!Number.isInteger(Minutes)||Minutes<15||Minutes>10080))throw Error("请填 15 至 10080 的整数");
 const unix=k=>f[k].value?Date.parse(f[k].value)/1000:0;
 const Start=unix("Start"),End=unix("End");
 if(!(Start===0&&End===0)&&!(Start>0&&End>Start))throw Error("请填写有效的维护起止时间，或同时清空");
 const lead=Number(f.LeadMinutes?.value||0);
 if(!Number.isInteger(lead)||lead<0||lead>10080)throw Error("提前提醒需填 0 至 10080 的整数");
 if(lead&&!Start&&!g.End)throw Error("请先填写维护时间");
 const request={ID:g.ID,Token:g.Token,Name,Minutes,Members,Start,End};
 if(Start){
  const Repeat=f.Repeat.value;
  if((Repeat==="weekly"&&End-Start>=604800)||(Repeat==="monthly"&&End-Start>=2419200))throw Error("每周维护须短于 7 天，每月维护须短于 28 天");
  request.Window={Repeat,Zone:Repeat?(g.Window?.Zone||Intl.DateTimeFormat().resolvedOptions().timeZone||"UTC"):"",
   Backups:f.Backups.checked,Copies:f.Copies.checked,Drills:f.Drills.checked};
  if(lead)request.Window.LeadMinutes=lead;
 }
 return request;
}

async function diagnosticGroupEditor(id,remove){
 const v=data.diagnostics.Schedule;
 const g=id?v.Groups.find(x=>x.ID===id):{ID:"",Token:"",Name:"",Minutes:-1,Members:[]};
 if(!g)throw Error("分组已变化，请刷新后重试");
 if(remove){
  if(!id||!confirm("删除分组「"+g.Name+"」并取消维护窗口？成员将沿用全局策略。"))return;
  await api("diagnostic-groups/delete","POST",{DiagnosticGroup:{ID:id,Token:g.Token}});
  await refresh();toast("已删除巡检分组");return;
 }
 show(id?"编辑巡检分组":"新建巡检分组",groupForm(v,g));
 const form=$("#diagnosticGroup"),submit=form.querySelector("button");
 form.elements.Mode.onchange=()=>{form.elements.Minutes.disabled=form.elements.Mode.value!=="interval"};
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  submit.disabled=true;
  try{
   const DiagnosticGroup=groupValues(form,g);
   const w=DiagnosticGroup.Window;
   const summary=w?"\n"+windowFrequency(w)+"维护，暂停"+windowTasks(w)+"。"+(w.LeadMinutes?"提前 "+w.LeadMinutes+" 分钟发送至全局渠道。":""):g.End?"\n将取消原维护窗口。":"";
   if(!confirm("确认将 "+DiagnosticGroup.Members.length+" 个对象设为"+groupInterval(DiagnosticGroup.Minutes)+"？移出成员将恢复全局策略。"+summary))return;
   await api("diagnostic-groups/save","POST",{DiagnosticGroup});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("巡检分组已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}

function diagnosticSchedule(report){
 const v=report.Schedule;
 if(!v)return "";
 const p=v.Policy;
 const times=[v.NextLocal,v.NextConnections,...(v.Groups||[]).map(g=>g.Due?Math.max(g.Due,(g.WindowStart??g.Start)<=g.Due?(g.WindowEnd??g.End):0):0)].filter(Boolean);
 const local=times.length?Math.min(...times):0;
 const pending=(v.Pending||[]).map(r=>esc(r.name)+"（连续失败 "+esc(r.failures)+" 次）");
 return '<article class="panel"><div class="title"><h2>自动巡检策略</h2>'+
  (report.Progress?.Running?"":button("diagnostic-policy","设置巡检策略"))+'</div>'+
  '<p class="reminderSummary">本机每 '+esc(p.LocalMinutes)+" 分钟 · "+
  (p.ConnectionMinutes?"全局连接每 "+esc(p.ConnectionMinutes)+" 分钟":"全局自动检查连接已关闭")+
  " · 连续失败 "+esc(p.Failures)+" 次告警 · "+(p.KeepDays?"历史保留 "+esc(p.KeepDays)+" 天":"历史不自动清理")+"</p>"+
  (report.Progress?.Running?"":'<p class="hint">下次本机检查 '+when(local)+(p.ConnectionMinutes?" · 下次检查连接（全局） "+when(v.NextConnections):"")+"</p>")+
  (pending.length?'<p class="reminderSummary">等待复查 · '+pending.join("、")+"</p>":"")+"</article>"+diagnosticGroupPanel(v,report.Progress?.Running);
}

function diagnosticPolicyForm(p){
 const fields=diagnosticFields.map(([key,label,min,max])=>
  `<label>${label}<input type="number" name="${key}" min="${min}" max="${max}" value="${esc(p[key])}" required></label>`);
 return '<form id="diagnosticPolicy"><div class="rules">'+fields.join("")+'</div>'+
  '<p class="hint">本机间隔 5 至 1440 分钟。连接间隔填 0 关闭，或填 15 至 10080 分钟。连接巡检同时检查本机，并访问未分组和继承全局的对象，维护中的成员除外。</p>'+
  '<p class="hint">手动和自动巡检共同计数，连续失败 1 至 10 次告警。容量沿用独立告警规则。历史保留 1 至 3650 天，填 0 不自动清理。每次完成巡检最多清理 100 轮过期记录。</p>'+
  '<button class="primary">保存巡检策略</button></form>';
}

function diagnosticPolicyValues(fields){
 const p={};
 for(const [key,label,min,max] of diagnosticFields){
  const raw=fields[key].value.trim(),n=Number(raw);
  if(!raw||!Number.isInteger(n)||n<min||n>max)throw Error(label+"应为 "+min+" 至 "+max+" 的整数");
  p[key]=n;
 }
 if(p.ConnectionMinutes&&p.ConnectionMinutes<15)throw Error("连接间隔最少 15 分钟，填 0 关闭");
 return p;
}

function diagnosticPolicyEditor(){
 const {Policy,Token}=data.diagnostics.Schedule;
 show("自动巡检策略",diagnosticPolicyForm(Policy));
 const form=$("#diagnosticPolicy"),submit=form.querySelector("button");
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  submit.disabled=true;
  try{
   const Diagnostics=diagnosticPolicyValues(form.elements);
   const warnings=[];
   if(Diagnostics.ConnectionMinutes&&Diagnostics.ConnectionMinutes!==Policy.ConnectionMinutes)
    warnings.push("将每 "+Diagnostics.ConnectionMinutes+" 分钟访问未分组和继承全局的对象，维护中的成员除外。");
   if(Diagnostics.KeepDays&&(!Policy.KeepDays||Diagnostics.KeepDays<Policy.KeepDays))
    warnings.push("下次巡检完成后开始永久删除超过 "+Diagnostics.KeepDays+" 天的巡检记录。备份文件不受影响。");
   if(warnings.length&&!confirm(warnings.join("\n")+"\n确认保存？"))return;
   await api("diagnostics/policy","PUT",{Token,Diagnostics});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("巡检策略已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}

function diagnosticsPage(d){
 const report=d.diagnostics;
 if(!report)return '<p role="status">正在读取巡检结果…</p>';
 const p=report.Progress,admin=d.me.Role==="admin",all=report.Checks;
 const actions=(admin?button("diagnostic-calendar","维护日历","30"):"")+(admin&&!p?.Running?button("diagnose","本机巡检","local")+button("diagnose","巡检并检查连接","connections","primary"):"")+button("diagnostic-export","导出 JSON");
 const mode=diagnosticModes[p?.Mode];
 const progress=p?.Started?'<div class="diagnosticProgress" role="status">'+esc(mode)+" · "+
  (p.Running?"执行中":"已结束")+" · 已检查 "+esc(p.Done)+" / "+esc(p.Total)+
  (p.Running?'<progress aria-label="巡检进度" '+(p.Total?'max="'+esc(p.Total)+'" value="'+esc(p.Done)+'"':"")+'></progress>':"")+
  "<small>开始 "+when(p.Started)+(p.Ended?" · 结束 "+when(p.Ended):"")+"</small>"+
  (p.Error?'<p class="bad">'+esc(p.Error)+"</p>":"")+"</div>":"";
 const top='<article class="panel health"><div class="title"><h2>巡检结果</h2><div>'+actions+'</div></div>'+
  progress+'<div class="riskTiles">'+Object.entries(diagnosticStates).map(([id,label])=>
  `<button data-do="diagnostic-filter" data-id="${id}" aria-pressed="${diagnosticFilter===id}" class="${{failed:"critical",warning:"warning",unknown:"review",ok:"clear"}[id]}"><span>${label}</span><strong>${all.filter(r=>r.state===id).length}</strong></button>`).join("")+'</div></article>';
 const checks=Object.keys(diagnosticStates).flatMap(k=>all.filter(r=>r.state===k&&(!diagnosticFilter||diagnosticFilter===k)));
 const rows=checks.map(r=>[
  esc(r.name)+"<small>"+esc(diagnosticGroups[r.group])+"</small>",
  `<span class="tag ${{failed:"failed",ok:"succeeded",warning:"risk-warning",unknown:""}[r.state]}">${diagnosticStates[r.state]}</span>`,
  esc(r.message),when(r.checked),esc(r.advice||"—"),
  r.group==="capacity"||r.group==="target"?button("page","存储池","pool"):r.group==="source"?button("page","来源主机","hosts"):button("page","运维中心","operations")
 ]);
 return top+(admin?diagnosticSchedule(report):"")+'<p class="hint">来源与目标池采用最近一次检查结果，超过 15 分钟建议复查。目标池只核对标识，写入能力请在「存储池」单独测试。</p>'+
  (diagnosticFilter?button("diagnostic-filter","显示全部",""):"")+
  table((diagnosticStates[diagnosticFilter]||"全部检查")+" · "+rows.length+" 项",["检查项","状态","结果","检查时间","处理建议","查看"],rows,"当前筛选条件下没有检查项")+(admin?diagnosticHistory(report):"");
}

async function diagnosticCommand(op,id){
 if(op==="diagnostic-calendar")return openMaintenanceCalendar(id);
 if(op==="diagnostic-group"||op==="diagnostic-remove")return diagnosticGroupEditor(id,op==="diagnostic-remove");
 if(op==="diagnostic-policy"){diagnosticPolicyEditor();return}
 if(op==="diagnostic-detail"){
  const csrf=data.me.CSRF;
  const rows=await api("diagnostics/"+encodeURIComponent(id));
  if(page==="diagnostics"&&data?.me.Role==="admin"&&data.me.CSRF===csrf&&!dialog.open)show("巡检 #"+id,diagnosticComparison(rows));
  return;
 }
 if(op==="diagnostic-next"||op==="diagnostic-prev"){
  if(op==="diagnostic-next")diagnosticCursors.push(id);
  else diagnosticCursors.pop();
  await refresh();return;
 }
 if(op==="diagnostic-filter"){diagnosticFilter=diagnosticFilter===id?"":id;render();return}
 if(op==="diagnostic-export"){
  const a=document.createElement("a");
  const {Checks,Progress}=data.diagnostics;
  const report={exported:new Date().toISOString(),Checks,Progress};
  a.href=URL.createObjectURL(new Blob([JSON.stringify(report,null,2)],{type:"application/json"}));
  a.download="system-diagnostics.json";a.click();
  setTimeout(()=>URL.revokeObjectURL(a.href),1000);return;
 }
 if(id==="connections"&&!confirm("将依次检查所有未处于维护窗口的已登记来源和目标池，包括连接业务服务器及读取目标池标识。确认开始？"))return;
 await api("diagnostics/"+id,"POST",{});
 diagnosticFilter="";diagnosticCursors=[];
 await refresh();
 toast("已提交巡检，请查看进度和各项结果");
}
