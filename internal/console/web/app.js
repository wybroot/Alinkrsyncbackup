"use strict";
const $=s=>document.querySelector(s);
const esc=x=>String(x??"").replace(/[&<>"']/g,ch=>({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[ch]));
const pages={home:"备份概览",risks:"风险中心",operations:"运维中心",diagnostics:"系统诊断",reports:"统计报表",connections:"业务配置",templates:"策略模板",hosts:"来源主机",jobs:"备份任务",runs:"运行记录",events:"日志查询",versions:"备份版本",inspections:"完整性巡检",drills:"恢复演练",copies:"副本管理",pool:"存储池",notices:"告警通知",incidents:"告警历史",audit:"操作审计",accounts:"账号与会话",settings:"系统配置"};
const noticeKinds={"maintenance-window":"维护窗口",freshness:"恢复点时效",missed:"计划未启动",anomaly:"异常变更",backup:"备份失败",drill:"恢复演练",control:"控制库备份",capacity:"容量",maintenance:"保留维护",source:"来源异常",inspection:"主池巡检",integrity:"完整性",test:"渠道测试"};
const noticeKind=k=>esc(noticeKinds[k]||diagnosticNotice(k)||replicaNotice(k)||(k.startsWith("replica-budget-")?"副本容量预警 · "+k.slice(15):"")||(k.startsWith("drill-")?"副本演练 · "+k.slice(6):k.startsWith("copy-")?"副本 #"+k.slice(5):k));
function noticePage(){
 const incidentTable=table("当前告警 · 待确认优先，最多 200 条",["任务","类型","发生时间","认领人","处置"],data.incidents.map(i=>[
  esc(i.job),noticeKind(i.kind),when(i.opened),i.ack?esc(i.ack):button("notice-ack","认领告警",i.id),button("incident-detail","查看处置",i.id)
 ]),"当前没有未恢复的告警");
 const channelsTable=table("已配置渠道",["渠道","类型","操作"],Object.entries(data.channels).map(([id,type])=>[
  esc(id),type==="email"?"邮件":"Webhook",button("notice-test","发送测试",id)
 ]),"仅启用站内告警。可在服务启动时用 -notifications 指定渠道配置。");
 const history=noticeFilters()+table("通知投递 · "+noticeRanges[noticeState],["渠道 / 任务","事件","发生时间","状态 / 已尝试","投递结果","操作"],data.outbox.map(o=>[
  esc(o.route)+"<small>"+esc(o.job)+"</small>",esc(noticeEvents[o.event]||o.event)+" · "+noticeKind(o.kind),when(o.created),
  badge(o.state)+"<small>"+esc(o.attempts)+" 次</small>",noticeDetail(o,data.reminders),
  button("notice-detail","投递详情",o.id)+(o.state==="failed"&&(o.event!=="raised"||!o.closed)?button("notice-retry","补发通知",o.id):"")
 ]),"暂无投递记录")+noticePager();
 return reminderSummary(data.reminders)+button("page","查看告警历史","incidents")+incidentTable+"<p class='hint'>认领即确认，记录经办人。系统检测到告警条件消失后自动解除。</p>"+channelsTable+history;
}
const roles={admin:"管理员",operator:"备份运维",restorer:"恢复员",auditor:"审计员"};
const labels={stopped:"已停止",queued:"排队中",running:"运行中",canceling:"取消中",canceled:"已取消",failed:"失败",succeeded:"成功",ready:"可用",suspect:"疑似损坏"};
Object.assign(labels,{previewing:"正在预览",preview:"待确认",reverting:"回退中",reverted:"已回退",interrupted:"已中断",partial:"部分完成",waiting:"等待计划",abandoned:"已放弃",retiring:"正在清理",expired:"已清理"});
Object.assign(labels,{sending:"投递中",paused:"已暂停",retired:"已停用"});
const active=r=>["queued","running","canceling"].includes(r.state);
const activeCopy=c=>active(c)&&!(c.state==="queued"&&c.enabled==="0");
const badge=s=>s?`<span class="tag ${esc(s)}">${esc(labels[s])}</span>`:"未运行";
const when=x=>x&&x!=="0"?new Date(/^\d+$/.test(x)?Number(x)*1000:x).toLocaleString("zh-CN",{hour12:false}):"—";
const size=x=>{
 if(typeof x==="string"&&/^\d+$/.test(x))x=Number(x);
 if(!Number.isInteger(x)||x<0)return "未知";
 const n=Math.max(0,Math.min(4,Math.floor(Math.log2(x||1)/10)));
 return (x/1024**n).toFixed(n?1:0)+" "+["B","KiB","MiB","GiB","TiB"][n];
};
function primaryTable(d){
 const checks=new Map((d.primaryChecks||[]).map(p=>[p.name,p]));
 return table("主池能力检测",["主池","协议","标识","试写","读回","硬链接","清理","最近检测","操作"],["default",...(d.primaries||[])].map(id=>{
  const p=checks.get(id),flag=k=>p?.[k]==="1"?"通过":"—";
  return [id==="default"?"默认主池":esc(id),"本地文件系统",flag("identity"),flag("written"),flag("readback"),flag("hardlink"),flag("cleaned"),p?esc(p.message)+"<small>"+when(p.checked)+"</small>":"未检测",button("primary-probe","检测主池",id)];
 }))+'<p class="hint">检测在工作目录试写 4 KiB，读回后创建硬链接并清理。结果仅代表检测当时的状态。</p>';
}
function planCapacityHTML({capacity:{Pool,Control},repo}){
 const free=Pool.Status==="unknown"?"未报告":size(Pool.Free);
 return '<p>主池剩余 '+free+'<small>'+esc(repo)+'</small></p>'+
  [["主池",Pool],["控制目录",Control]].map(([name,v])=>v.Message?'<p class="alert">'+name+' · '+esc(v.Message)+'</p>':"").join("");
}
function capacityTable(capacity,additional){
 if(!capacity)return "";
 const gauge=(free,total,format)=>{
  if(!total)return "未报告";
  const used=100*(total-free)/total;
  return "<meter min='0' low='80' high='95' optimum='0' max='100' value='"+used+"'></meter> "+
   (Math.floor(used*10)/10).toFixed(1)+"%<small>剩余 "+format(free)+" / "+format(total)+"</small>";
 };
 return table("容量监测",["位置","空间使用率","inode 使用率","状态"],[["默认主池",capacity.Pool],...Object.entries(additional||{}).map(([name,v])=>["主池 "+esc(name),v]),["控制目录",capacity.Control]].map(([name,v])=>[
   name,gauge(v.Free,v.Total,size),gauge(v.FreeInodes,v.Inodes,n=>n.toLocaleString("zh-CN")),
   esc(v.Message||"正常")
 ]))+"<p class='hint'>使用率达到 80% 时预警，达到 95% 时暂停新备份。同一文件系统的可用量不能相加。</p>";
}
const button=(op,title,id="",style="")=>`<button class="${style}" data-do="${op}" data-id="${esc(id)}">${title}</button>`;
const table=(title,heads,rows,empty="暂无记录")=>`<article class="panel"><div class="title"><h2>${esc(title)}</h2></div>${rows.length?
 `<div class="scroll"><table><thead><tr>${heads.map(h=>`<th>${h}</th>`).join("")}</tr></thead>
 <tbody>${rows.map(row=>`<tr>${row.map(v=>`<td>${v}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`:
 `<div class="empty">${empty}</div>`}</article>`;
let data,page="home",timer,notice,logWatch=null,generation=0,runWatch=null;
let historyQuery="",historyCursors=[""],deliveryCursors=[""],focusList="";
let copyState="",copyCursors=[""];
const copyRanges={"":"优先关注",all:"全部历史",failed:"复制或复核失败",warning:"读回告警",pending:"待完成",verified:"当前可供演练"};
function resetCopyHistory(state=""){
 copyState=state;copyCursors=[""];
}
function copyFocus(){
 return (focusList.startsWith("one:")?focusList.slice(4):"").split(":");
}
function copyRangeButtons(){
 const items=Object.entries(copyRanges).map(([key,label])=>key===copyState?"<b>"+label+"</b>":button("copy-range",label,key));
 return '<div class="pager">'+items.join(" ")+"</div>";
}
function copyPager(count){
 if(!copyState)return '<p class="hint">运行中、读回告警和失败记录优先显示，最多 200 条。选择「全部历史」可翻页。</p>';
 return '<div class="pager">'+(copyCursors.length>1?button("copy-prev","上一页"):"")+" 第 "+copyCursors.length+" 页 · 本页 "+count+" 条 "+(data.nextCopy?button("copy-next","下一页"):"")+"</div>";
}
async function copyHistoryCommand(op,id){
 if(op==="copy-range")resetCopyHistory(id);
 if(op==="copy-prev"&&copyCursors.length>1)copyCursors.pop();
 if(op==="copy-next"&&data.nextCopy)copyCursors.push(data.nextCopy);
 await refreshHistory();
}
let eventQuery="",eventCursors=[""];
let runQuery="",runCursors=[""];
let auditQuery="",auditCursors=[""];
const auditLabels={recorded:"已记录",succeeded:"成功",failed:"失败",partial:"部分完成",canceled:"已取消"};
function auditFilters(area){
 area.hidden=false;
 if(area.firstChild&&area.dataset.mode==="audit")return;
 area.dataset.mode="audit";
 area.innerHTML=`<form id="auditForm" class="filters">
 <label>账号<input name="actor" maxlength="64" placeholder="完整账号或 @worker"></label>
 <label>操作<input name="action" maxlength="64" placeholder="含关键字"></label>
 <label>对象标识<input name="target" maxlength="64" placeholder="含关键字"></label>
 <label>结果<select name="outcome"><option value="">全部结果</option>${Object.entries(auditLabels).map(([k,v])=>'<option value="'+k+'">'+v+'</option>').join("")}</select></label>
 <label>日期从<input type="date" name="start"></label><label>至（含当天）<input type="date" name="end"></label>
 <div><button class="primary">查询</button> <button type="button" data-do="audit-reset">重置</button></div></form>`;
 const form=$("#auditForm");
 for(const [k,v] of new URLSearchParams(auditQuery))if(form.elements.namedItem(k))form.elements.namedItem(k).value=v;
 form.onsubmit=e=>{
  e.preventDefault();
  const q=new URLSearchParams(new FormData(form)),a=q.get("start"),b=q.get("end");
  if(a&&b&&a>b)return toast("开始日期不能晚于结束日期");
  if(a)q.set("from",Date.parse(a+"T00:00:00")/1000);
  if(b){const end=new Date(b+"T00:00:00");end.setDate(end.getDate()+1);q.set("until",end.getTime()/1000)}
  auditQuery=q.toString();auditCursors=[""];refreshHistory();
 };
}
function auditTable(){
 const note=["admin","auditor"].includes(data.me.Role)?"全部账号":"仅当前账号";
 return '<p class="hint">'+note+' · 已记录表示操作已登记，执行结果请查看后续记录。按上次查询条件导出。CSV 和 JSON 最多 5000 条，ZIP 包含全部匹配记录，每 1000 条一份，不删除原记录。</p>'+
 button("audit-csv","导出 CSV")+" "+button("audit-json","导出 JSON")+" "+button("audit-archive","归档 ZIP")+'<span id="auditProgress" role="status"></span>'+
 table("操作审计",["时间","账号","操作","对象标识","结果"],(data.audit||[]).map(a=>[when(a.at),esc(a.actor),esc(a.action),esc(a.target),auditLabels[a.outcome]||"已记录"]),"没有匹配的操作记录")+
 (auditCursors.length>1?button("audit-prev","上一页"):"")+" 第 "+auditCursors.length+" 页 "+(data.nextAudit?button("audit-next","下一页"):"");
}
function auditCSV(items){
 return csvDocument([["时间（UTC）","账号","操作","对象标识","结果"],...items.map(a=>[new Date(Number(a.at)*1000).toISOString(),a.actor,a.action,a.target,auditLabels[a.outcome]||"已记录"])]);
}
let auditTransfer=null;
function cancelAuditTransfer(){
 auditTransfer?.abort();
 auditTransfer=null;
}
async function saveAuditArchive(){
 const current=generation,query=new URLSearchParams(auditQuery),progress=$("#auditProgress");
 query.delete("start");query.delete("end");
 const transfer=new AbortController();
 cancelAuditTransfer();auditTransfer=transfer;
 progress.innerHTML=' 正在归档… '+button("audit-cancel","取消归档");
 try{
  const response=await fetch("/api/v1/audit/archive?"+query,{method:"POST",headers:{"Content-Type":"application/json","X-CSRF-Token":data.me.CSRF},body:"{}",signal:transfer.signal});
  if(!response.ok)throw Error((await response.text()).trim()||"归档失败");
  const name=response.headers.get("Content-Disposition")?.match(/"(audit-[a-f0-9]{32}\.zip)"/)?.[1];
  if(!name||response.headers.get("Content-Type")!=="application/zip")throw Error("归档响应格式无效");
  const blob=await response.blob();
  if(transfer.signal.aborted||current!==generation||page!=="audit")return;
  const a=document.createElement("a");
  a.download=name;a.href=URL.createObjectURL(blob);
  a.click();setTimeout(()=>URL.revokeObjectURL(a.href),60000);
  progress.textContent=" 已生成 "+name+" · "+size(blob.size)+"。可在操作审计中核对 SHA-256。";
 }catch(err){
  if(transfer.signal.aborted){progress.textContent=" 已取消归档";return}
  progress.textContent=" 未保存归档";
  throw err;
 }finally{if(auditTransfer===transfer)auditTransfer=null}
}
async function auditCommand(op){
 if(op==="audit-cancel"){cancelAuditTransfer();return}
 if(op==="audit-archive")return saveAuditArchive();
 if(op==="audit-csv"||op==="audit-json"){
  const current=generation;
  const rows=await api("audit/export?"+auditQuery,"POST",{});
  if(page!=="audit"||generation!==current)return;
  if(op==="audit-json")return downloadArchiveJSON(rows,"audit");
  const a=document.createElement("a");
  a.download="audit.csv";a.href=URL.createObjectURL(new Blob([auditCSV(rows)],{type:"text/csv;charset=utf-8"}));
  a.click();setTimeout(()=>URL.revokeObjectURL(a.href),60000);return;
 }
 if(op==="audit-reset"){auditQuery="";auditCursors=[""];$("#filters").replaceChildren();versionFilters()}
 if(op==="audit-prev"&&auditCursors.length>1)auditCursors.pop();
 if(op==="audit-next"&&data.nextAudit)auditCursors.push(data.nextAudit);
 await refreshHistory();
}
function historyPath(){
 if(page==="runs"){
  const q=new URLSearchParams(runQuery);q.set("runs","1");q.set("before",runCursors.at(-1));return "dashboard?"+q;
 }
 if(page==="audit"){
  const q=new URLSearchParams(auditQuery);q.set("audit","1");q.set("before",auditCursors.at(-1));return "dashboard?"+q;
 }
 if(page==="incidents"){
  const params=new URLSearchParams(incidentQuery);params.set("incidents","1");params.set("before",incidentCursors.at(-1));return "dashboard?"+params;
 }
 if(page==="notices"&&noticeState)return "dashboard?noticeState="+noticeState+(noticeCursors.at(-1)?"&noticeBefore="+encodeURIComponent(noticeCursors.at(-1)):"");
 if(page==="home"||page==="risks")return "dashboard?health=1";
 if(page==="copies"){
  const [job,target]=copyFocus(),q=new URLSearchParams();
  if(job)q.set("copyJob",job);
  if(target)q.set("copyTarget",target);
  if(copyState)q.set("copyState",copyState);
  if(copyCursors.at(-1))q.set("copyBefore",copyCursors.at(-1));
  return q.toString()?"dashboard?"+q:"dashboard";
 }
 if(page==="reports")return "dashboard?reports=1"+(reportQuery?"&"+reportQuery:"");
 if(page==="inspections")return "dashboard?inspections=1"+(inspectionJob?"&job="+encodeURIComponent(inspectionJob):"");
 if(page==="drills")return "dashboard?drills=1";
 if(page==="templates")return "dashboard?templates=1";
 if(page==="connections")return "dashboard?connections=1";
 if(page==="settings")return "dashboard?settings=1";
 if(page==="accounts")return "dashboard?accounts=1";
 if(page==="diagnostics")return "dashboard?diagnostics=1"+(diagnosticCursors.length?"&before="+encodeURIComponent(diagnosticCursors.at(-1)):"");
 if(page==="operations")return "dashboard?operations=1";
 if(page==="events"){
  const params=new URLSearchParams(eventQuery);
  params.set("events","1");params.set("before",eventCursors.at(-1));
  return "dashboard?"+params;
 }
 if(page!=="versions")return "dashboard";
 const params=new URLSearchParams(historyQuery);
 params.set("history","1");params.set("before",historyCursors.at(-1));
 if(deliveryCursors.at(-1))params.set("deliveryBefore",deliveryCursors.at(-1));
 return "dashboard?"+params;
}
function versionFilters(){
 const area=$("#filters");
 if(page==="audit")return auditFilters(area);
 const runs=page==="runs",logs=page==="events"||runs,incidents=page==="incidents";
 area.hidden=page!=="versions"&&!logs&&!incidents||page==="versions"&&data.poolOnly&&data.me.Scope.startsWith("replica:");
 if(area.hidden){area.replaceChildren();return}
 if(area.firstChild&&area.dataset.mode===page)return;
 area.dataset.mode=page;
 const opts=data.jobs.map(j=>'<option value="'+esc(j.id)+'">'+esc(j.name)+'</option>').join("");
 const statuses=incidents?Object.entries(incidentStatuses):logs?["succeeded","failed","running","queued","canceling","canceled"].map(s=>[s,labels[s]]):
  [["ready","可恢复"],["suspect","疑似损坏"],["locked","已锁定"],["warning","异常待复核"],["expiring","计划清理"]];
 if(runs)statuses.unshift(["active","排队和运行中"]);
 area.innerHTML=`<form id="historyForm" class="filters">
  <label>任务<select name="job"><option value="">全部任务</option>${incidents?'<option value="@system">系统</option>':""}${opts}</select></label>
  <label>${logs?"运行状态":"状态"}<select name="status"><option value="">全部状态</option>${statuses.map(([s,title])=>'<option value="'+s+'">'+title+'</option>').join("")}</select></label>
  <label>${incidents?"发生":runs?"入队":logs?"事件":"数据"}日期从<input type="date" name="start"></label><label>至（含当天）<input type="date" name="end"></label>
  <label>关键字<input name="q" maxlength="64" placeholder="${incidents?"编号、任务名、类型代码或认领人":runs?"任务名、阶段、运行 ID 或触发者":logs?"事件、运行 ID 或触发者":"任务名、版本 ID 或批次"}"></label>
  <div><button class="primary">查询</button> <button type="button" data-do="clearFilters">重置</button></div>
 </form>`;
 const form=$("#historyForm");
 for(const [k,v] of new URLSearchParams(incidents?incidentQuery:runs?runQuery:logs?eventQuery:historyQuery))if(form.elements.namedItem(k))form.elements.namedItem(k).value=v;
 form.onsubmit=e=>{
  e.preventDefault();
  const params=new URLSearchParams(new FormData(form));
  const start=params.get("start"),end=params.get("end");
  if(start&&end&&start>end)return toast("开始日期不能晚于结束日期");
  if(start)params.set("from",Date.parse(start+"T00:00:00")/1000);
  if(end){const next=new Date(end+"T00:00:00");next.setDate(next.getDate()+1);params.set("until",next.getTime()/1000)}
  if(incidents){incidentQuery=params.toString();incidentCursors=[""]}
  else if(runs){runQuery=params.toString();runCursors=[""];focusList=""}
  else if(logs){eventQuery=params.toString();eventCursors=[""]}
  else{historyQuery=params.toString();historyCursors=[""]}
  refreshHistory();
 };
}
async function refreshHistory(){
 $("#body").innerHTML='<p class="hint" role="status">正在查询…</p>';
 await refresh();
}
const dialog=$("dialog");
dialog.onclose=()=>{if(!dialog.open){runWatch=null;logWatch=null;stopBackfill();stopArchiveView()}if(!dialog.open&&$("#accountForm,#settingsForm,#connectionForm,#restoreForm,#applyRestore,.incident"))$("#detail").replaceChildren()};
function signedOut(){
 cancelAuditTransfer();
 deliveryWarnings.clear();renderDeliveryWarnings();
 runWatch=null;logWatch=null;
 taskCalendarView=null;taskCalendarRequest++;
 diagnosticFilter="";diagnosticCursors=[];
 incidentQuery="";incidentCursors=[""];
 riskFilter=riskLevel="";riskPage=0;resetCopyHistory();resetNoticeHistory();
 runQuery="";runCursors=[""];
 eventQuery="";eventCursors=[""];
 hostGroupFilter="";auditQuery="";auditCursors=[""];
 historyQuery="";historyCursors=[""];deliveryCursors=[""];focusList="";$("#filters").replaceChildren();
 generation++;clearTimeout(timer);inspectionJob="";reportQuery="";data=null;page="home";dialog.close();
 $("#body").replaceChildren();$("#detail").replaceChildren();$("#app").hidden=true;$("#signin").hidden=false;
}
function toast(msg){
 $("#toast").textContent=msg;$("#toast").hidden=false;clearTimeout(notice);
 notice=setTimeout(()=>$("#toast").hidden=true,3800);
}
function apiTimeout(path){
 if(path.startsWith("restores/"))return 21600000;
 // Allow for connection setup and delivery of the server's five-minute timeout response.
 if(/^archive-points\/[^/]+\/(timeline|verify-file|check-preview)$/.test(path)||
    /^archive-checks\/[^/]+\/retry-preview$/.test(path))return 330000;
 return 30000;
}
const incompleteDownload="下载不完整，请检查网络连接，若反复失败请联系管理员校验版本";
async function api(path,method="GET",body){
 const started=generation;
 const headers={"Content-Type":"application/json","X-CSRF-Token":data?.me.CSRF||""};
 if(method==="POST"&&path.endsWith("/runs")){
  headers["Idempotency-Key"]=Array.from(crypto.getRandomValues(new Uint8Array(16)),b=>b.toString(16).padStart(2,"0")).join("");
 }
 const res=await fetch("/api/v1/"+path,{headers,method,body:JSON.stringify(body),signal:AbortSignal.timeout(apiTimeout(path))});
 if(!res.ok){
  // A response started before login must not discard a newer session.
  if(res.status===401&&started===generation&&headers["X-CSRF-Token"]===(data?.me.CSRF||""))signedOut();
  throw Object.assign(Error((await res.text()).trim()||"请求失败"),{status:res.status});
 }
 if(path!=="restores/download")return res.json();
 const type=(res.headers.get("Content-Type")||"").split(";")[0].trim().toLowerCase();
 if(res.status!==200||type!=="application/octet-stream"){
  res.body?.cancel().catch(()=>{});
  throw Error(incompleteDownload);
 }
 let file;
 try{file=await res.blob()}catch{throw Error(incompleteDownload)}
 // Fetch decodes compressed responses, but Content-Length counts wire bytes.
 const length=res.headers.get("Content-Length");
 if(length!==null&&!res.headers.get("Content-Encoding")&&file.size!==Number(length))throw Error(incompleteDownload);
 return file;
}
function runMetrics(r){
 const details=[];
 if(r.primary||r.hours)details.push("主池 "+esc(r.primary||"默认主池"));
 if(r.entries)details.push(esc(r.entries)+" 个条目 · 逻辑大小 "+size(r.bytes));
 if(r.estimateExit)details.push("rsync 估算退出码 "+esc(r.estimateExit));
 if(r.transferExit)details.push("rsync 传输退出码 "+esc(r.transferExit));
 if(r.hours)details.push((Number(r.rate)?esc(r.rate)+" KiB/s":"未限速")+" · 超时 "+esc(r.hours)+" 小时");
 return details.map(text=>"<small>"+text+"</small>").join("");
}
function progress(r,showMeter=active(r)){
 const value=/^[^%\n]*? (\d{1,3})%(?:\s|$)/.exec(r.phase);
 const pct=value?Math.min(100,Number(value[1])):null;
 return esc(r.phase)+(showMeter?`<progress aria-label="当前阶段" max="100" ${pct===null?"":'value="'+pct+'"'}></progress>`+(pct===100?"<small>当前阶段完成，等待最终结果</small>":""):"");
}
function render(){
 const {me,hosts=[],jobs,runs=[],versions,available=[]}=data;
 const admin=me.Role==="admin",write=admin||me.Role==="operator";
 const restore=me.Role==="restorer"||(admin&&data.destinations?.length>0);
 const [single,copyTarget]=copyFocus();
 const {targets=[]}=data;
 const selected=r=>!single||(r.job===single&&(!copyTarget||r.target===copyTarget));
 const copies=(data.copies||[]).filter(selected),replicas=(data.replicas||[]).filter(selected);
 const nav=Object.keys(pages).filter(k=>(!data.poolOnly||k!=="pool")&&(admin||!["notices","incidents","settings","connections","templates"].includes(k))&&(write||!["hosts","operations","diagnostics","events"].includes(k))&&(me.Role!=="restorer"||!["risks","runs","copies","drills","inspections","reports"].includes(k)));
 if(!nav.includes(page))page="home";
 $("nav").innerHTML=nav.map(k=>button("page",pages[k],k,k===page?"active":"")).join("");
 $("#account").textContent=me.Name+" · "+roles[me.Role];
 $("header h1").textContent=pages[page];
 const addHost=admin&&available.length?button("host","＋ 登记主机","","primary"):"";
 const addJob=write&&hosts.length&&!me.Scope?.startsWith("job:")?button("job","＋ 新建任务","","primary"):"";
 $("#actions").innerHTML=page==="hosts"?addHost:page==="jobs"||page==="home"?addJob||addHost:"";
 if(page==="reports")$("#actions").innerHTML=button("report-reset","重置为近 7 天")+(data.report?button("report-csv","导出 CSV")+button("report-json","导出 JSON"):"");
 if(page==="accounts"&&admin)$("#actions").innerHTML=button("account-create","＋ 新增账号","","primary");
 if(page==="settings"&&admin&&data.settings)$("#actions").innerHTML=button("settings-edit","编辑运行配置","","primary");
 versionFilters();
 const counts=data.poolOnly?[]:[["备份任务",jobs.length,"jobs"],...(me.Role==="restorer"?[]:[["排队和运行中",data.health?.Active??runs.filter(active).length,"active"]]),["暂无可用版本",jobs.filter(j=>j.archived!=="1"&&!j.latest).length,"unprotected"],["默认主池可用",data.free==null?"未报告":size(data.free),"pool"]];
 const stats=data.poolOnly?"":`<div class="stats">${counts.map(([k,v,id])=>`<button data-do="focus" data-id="${id}"><small>${k} ↗</small><strong>${v}</strong></button>`).join("")}</div>`;
 const alarms=data.alarms||[];
 const alerts=alarms.filter(a=>a.kind!=="capacity"||!data.capacity||Object.values(data.primaryCapacity||{}).some(v=>v.Message)).map(a=>esc(a.name)+" · "+esc(a.message))
  .concat(jobs.filter(j=>j.lastState==="failed"&&!alarms.some(a=>a.job===j.id)).map(j=>esc(j.name)+" 最近一次备份失败"))
  .concat(versions.filter(v=>v.status==="suspect"&&!alarms.some(a=>a.job===v.job&&a.kind==="integrity")).map(v=>esc(v.name)+" 版本 "+esc(v.id)+" 疑似损坏"));
 if(data.capacity){
  for(const [name,v] of [["主池",data.capacity.Pool],["控制目录",data.capacity.Control]])if(v.Message)alerts.push(name+" · "+esc(v.Message));
 }else if(!data.poolOnly&&data.free==null)alerts.push("无法读取存储池容量");
 const warnings=alerts.map(a=>`<p class="alert">${a}</p>`).join("");
 const flows=new Map((data.flows||[]).map(f=>[f.job,f]));
 const limitedView=()=>'<p class="hint">恢复范围 · '+esc(scopeLabel(data,me.Scope))+'</p>'+
  (me.Scope.startsWith("replica:")?archiveButtons():button("page","查看已授权版本","versions"));
 const jobTable=()=>data.poolOnly?limitedView():table("任务与计划",["任务 / 来源","计划","下次执行","最近可用版本","最近运行",...(write?["操作"]:[])],jobs.filter(j=>matchesJobFilter(j,focusList)).map(j=>[
  esc(j.name)+"<small>"+esc(hosts.find(h=>h.id===j.host)?.name||j.host)+"</small>"+
   (hosts.find(h=>h.id===j.host)?.type==="Windows · 静态文件批次"?"<small>签发凭证用任务 ID · "+esc(j.id)+"</small>":""),
  (j.archived==="1"?"已归档":j.due==="0"?"已停用":esc(j.cron))+"<small>"+esc(j.zone)+"</small>"+flowBadge(flows.get(j.id))+"<small>主池 · "+esc(j.primary||"默认主池")+"</small>",when(j.due),when(j.latest)+freshnessBadge(j)+"<small>最近主池演练通过 "+when(j.lastDrill)+"</small><small>"+button("history","查看版本",j.id)+"</small>",badge(j.lastState),
  ...(write?[planButtons(j,admin)]:[])
 ]),focusList?"没有符合条件的任务":"尚未创建任务。请先登记来源。");
 const runTable=rows=>table("运行记录",["任务 / 触发者","排队时间","耗时","状态","阶段与结果","操作"],rows.map(r=>[
  esc(r.name)+"<small>"+esc(r.actor)+"</small>",when(r.created),r.started?Math.max(0,Math.floor((Number(r.ended)||Date.now()/1000)-Number(r.started)))+" 秒":"—",badge(r.state),progress(r)+runMetrics(r),
  button("run-detail","详情",r.id)+(write?button("log","日志",r.id)+(active(r)&&r.phase!=="发布"&&r.state!=="canceling"?button("cancel","取消",r.id):r.state==="failed"&&!jobs.some(j=>j.id===r.job&&j.archived==="1")?button("run","重试",r.job):""):"")
 ]));
 let html;
 switch(page){
 case "reports":html=data.report?reportsPage(data):'<p role="status">生成统计报表…</p>';break;
 case "inspections":html=data.inspectionPlans?inspectionsPage(data):'<p role="status">读取巡检记录…</p>';break;
 case "drills":html=data.drills?drillsPage({...data,drillPlans:data.drillPlans.filter(selected),drills:data.drills.filter(selected)}):'<p role="status">读取演练记录…</p>';break;
 case "templates":html=data.templates?templatesPage():'<p role="status">读取策略模板…</p>';break;
 case "connections":html=data.profiles?connectionsPage():'<p role="status">读取业务配置…</p>';break;
 case "settings":html=data.settings?settingsPage(data.settings):'<p role="status">读取运行配置…</p>';break;
 case "accounts":html=data.sessions?accountPage(data):'<p role="status">正在读取会话…</p>';break;
 case "diagnostics":html=diagnosticsPage(data);break;
 case "operations":html=data.operations?operationsPage(data):'<p role="status">读取监控数据…</p>';break;
 case "events":html=eventPage(data,eventCursors.length);break;
 case "risks":html=healthPanel(true);break;
 case "home":html=stats+(me.Role==="restorer"?warnings:healthPanel(false))+(runs.length?runTable(runs.slice(0,8)):"")+jobTable();break;
 case "jobs":html=(admin?button("task-calendar","任务日历与资源冲突","7"):"")+(data.poolOnly?"":jobFilters(jobs,focusList))+jobTable();break;
 case "notices":html=noticePage();break;
 case "incidents":html=incidentHistoryPage(data);break;
 case "hosts":html=hostTable(hosts,admin);break;
 case "runs":html=(focusList==="active"?button("clearFilters","进行中 · 显示全部记录"):"")+runTable(runs)+'<div class="pager">'+(runCursors.length>1?button("prevRuns","上一页"):"")+" 第 "+runCursors.length+" 页 · 本页 "+runs.length+" 条 "+(data.nextRun?button("nextRuns","下一页"):"")+"</div>";break;
 case "versions":
  if(data.poolOnly&&me.Scope.startsWith("replica:")){html=limitedView();break}
  html=(restore&&!data.poolOnly?archiveButtons():"")+table("备份版本 · 第 "+historyCursors.length+" 页",["任务 / 版本 ID","数据时间 / 批次","状态 / 最近校验","条目 / 大小","保护状态",...(restore?["恢复"]:[]),...(write?["操作"]:[])],versions.map(v=>[
  esc(v.name)+"<small>"+esc(v.id)+"</small><small>主池 · "+esc(v.primary||"默认主池")+"</small>",when(v.dataTime)+"<small>"+esc(v.batch||"文件采集")+"</small>",
  badge(v.status)+"<small>"+(v.requested==="1"?"等待校验":when(v.checked))+"</small>",
  esc(v.entries)+"<small>"+size(v.bytes)+"</small>",
  guardStatus(v),
  ...(restore?[v.status==="ready"?button("restore","浏览 / 恢复",v.id):"—"]:[]),
  ...(write?[(v.requested==="1"?"":button("verify","读回校验",v.id))+guardButtons(v,admin)]:[])
 ]),"没有符合条件的版本，请调整查询条件")+'<div class="pager">'+(historyCursors.length>1?button("prevVersions","上一页"):"")+"<span>本页 "+versions.length+" 条</span>"+(data.nextVersion?button("nextVersions","下一页"):"")+"</div>"+(restore?deliveryTable():"");break;
 case "copies":
  html=(single?"":button("replica-filter",focusList==="replica-alert"?"显示全部复制任务":"仅看时效与一致性异常 · "+replicas.filter(r=>replicaWarnings(r).length).length,""))+
  table("复制任务",["来源 → 目标","触发方式","本地最近可用","副本最近通过","待同步 / 保护容量","已核验逻辑大小",...(admin?["操作"]:[])],replicas.filter(r=>focusList!=="replica-alert"||replicaWarnings(r).length).map(r=>[
   esc(r.name)+" → "+esc(r.target),(r.enabled==="0"?"已暂停":r.cron?esc(r.cron)+"<small>"+esc(r.zone)+"</small>":"主版本发布后")+(r.recheck==="1"?"<small>每 "+esc(r.days||30)+" 天复核</small>":""),
   when(jobs.find(j=>j.id===r.job)?.latest),when(r.latest)+replicaHealth(r),replicaPending(r),replicaUsage(r),
   ...(admin?[(r.enabled==="1"?button("pause","暂停",r.id):button("resume","恢复",r.id))+button("backfill-open","历史覆盖与补复制",r.id)+button("replica-freshness","副本时效",r.id)+(r.gap?button("replica-catch-up","补复制最新版本",r.id):"")+button("replica-retention","保留与预警",r.id)+button("cleanup-list","安全清理",r.id)]:[])
  ]),focusList==="replica-alert"?"当前没有时效与一致性异常":single?"未找到对应的复制任务":"先在「存储池」测试目标，再从「备份任务」创建副本。")+
  copyRangeButtons()+table("复制记录 · "+copyRanges[copyState],["任务 / 目标","数据时间 / 源版本","状态","阶段 / 尝试次数","上次读回通过",...(write?["操作"]:[])],copies.map(c=>[
   esc(c.name)+"<small>"+esc(c.target)+"</small>",when(c.dataTime)+"<small>"+esc(c.origin)+"</small><small>副本 #"+esc(c.id)+"</small>",copyStatus(c),
   progress(c,activeCopy(c))+"<small>"+esc(c.attempts)+" 次</small>"+button("copy-detail","复制详情",c.id),when(c.checked),
   ...(write?[copyRowAction(c)+(admin&&["waiting","queued","failed"].includes(c.state)?button("abandon","放弃",c.id):"")]:[])
  ]),"没有符合条件的复制记录")+copyPager(copies.length);break;
 case "pool":html=table("本机存储池",["仓库标识","可用空间","发布检查"],[[esc(data.repo),size(data.free),"签名清单 · 全量读回校验"]])+capacityTable(data.capacity,data.primaryCapacity)+
  (admin?primaryTable(data)+targetTable(targets):"");break;
 case "audit":html=auditTable();break;
 }
 if(single&&["jobs","copies","drills"].includes(page))html='<div class="title"><b>当前任务 · '+esc(jobs.find(j=>j.id===single)?.name||"无权查看")+(copyTarget?" → "+esc(copyTarget):"")+'</b><div>'+(copyTarget?button("risk-copy","查看同任务全部目标",single)+" ":"")+button("page","显示全部",page)+" "+button("page","返回风险中心","risks")+"</div></div>"+html;
 if($("#body").innerHTML!==html)$("#body").innerHTML=html;
 if(page==="hosts"&&$("#hostFilter"))$("#hostFilter").onchange=e=>{hostGroupFilter=e.target.value;render()};
 if(page==="reports"&&data.report)bindReportForm();
 if(page==="inspections"&&$("#inspectionJob"))$("#inspectionJob").onchange=e=>{inspectionJob=e.target.value;refresh()};
}
// Keep the event list stable while checking the session and any open run.
async function checkEventSession(current){
 const log=logWatch;
 try{
  const me=await api("me");
  if(current!==generation)return;
  if(me.CSRF!==data.me.CSRF){signedOut();return}
  if(currentLog(log))await logs(log.id);
  if(dialog.open&&runWatch)await updateRunDetail(runWatch);
 }catch(e){
  if(current===generation){
   if(log)logError(log,e);else toast(e.message);
  }
 }finally{
  if(current===generation)timer=setTimeout(()=>checkEventSession(current),5000);
 }
}
async function refresh(){
 cancelAuditTransfer();
 clearTimeout(timer);
 const current=++generation,log=logWatch;
 try{
  const next=await api(historyPath());
  if(current!==generation)return;
  if(data&&data.me.CSRF!==next.me.CSRF){
   signedOut();toast("登录账号或会话已变化，请重新登录");return;
  }
  data=next;
  render();
  $("#signin").hidden=true;$("#app").hidden=false;
  $("#sync").className="";
  $("#sync").textContent="更新于 "+new Date().toLocaleTimeString("zh-CN")+" · 时间按浏览器所在时区显示"+(page==="events"?" · 点击查询刷新日志":"");
  if(currentLog(log))await logs(log.id);
  if(dialog.open&&runWatch)await updateRunDetail(runWatch);
 }catch(e){
  if(current!==generation)return;
  logError(log,e);
  if(runWatch&&dialog.open&&!runWatch.submitting)$("#dialogError").textContent="连接中断，正在重连。显示的是上次获取的运行信息。";
  $("#sync").className="bad";
  $("#sync").textContent=(page==="audit"||page==="events"||page==="reports"?"查询失败，请重新查询。":"刷新失败，正在重连。")+e.message;
  $("#error").textContent=e.message;
 }finally{
  if(current===generation){
   const busy=runWatch?.active||data?.diagnostics?.Progress?.Running||data?.runs?.some(active)||data?.copies?.some(activeCopy)||data?.deliveries?.some(active)||data?.drills?.some(active)||data?.inspections?.some(active);
   if(page==="audit"||page==="events"||page==="reports")timer=setTimeout(()=>checkEventSession(current),5000);
   else timer=setTimeout(refresh,busy&&page!=="operations"?1000:5000);
  }
 }
}
function show(title,html){
 runWatch=null;logWatch=null;
 $("dialog h2").textContent=title;$("#detail").innerHTML=html;$("#dialogError").textContent="";
 dialog.showModal();
}
function runDetailHTML({run:r,attempts,stages=[],latest}){
 const elapsed=(a,b)=>a&&b?Math.max(0,Number(b)-Number(a))+" 秒":"—";
 const until=String(Math.floor(Date.now()/1000));
 const canRetry=["failed","canceled"].includes(r.state)&&["admin","operator"].includes(data.me.Role)&&
  data.jobs.some(j=>j.id===r.job&&j.archived!=="1")&&!attempts.some(active)&&
  !data.runs?.some(other=>other.job===r.job&&active(other))&&!data.flows?.some(f=>f.job===r.job&&f.before==="restricted");
 return "<h3>"+esc(r.name)+" · "+badge(r.state)+"</h3><p>"+esc(r.id)+" · "+esc(r.actor)+"</p>"+
 table("本次运行",["入队","开始","结束","排队耗时","执行耗时"],[[when(r.created),when(r.started),when(r.ended),
 elapsed(r.created,r.started||r.ended||until),elapsed(r.started,r.ended||until)]])+
 "<p>"+progress(r)+runMetrics(r)+"</p>"+
 (["failed","canceled"].includes(r.state)?'<p class="hint">'+(latest?"当前最近可用版本 · "+when(latest.dataTime)+" "+button("run-version","查看版本 "+esc(latest.id),latest.id):"当前未找到可用的主池版本")+"</p>":"")+
 (canRetry?button("run-again","按当前计划重新备份",r.job):"")+
 (stages.length?table("执行阶段",["阶段","开始","耗时","最近进度"],stages.map((s,i)=>[
  esc(s.stage),when(s.started),elapsed(s.started,stages[i+1]?.started||r.ended||until),esc(s.detail)
 ])):"")+
 (r.retryDue?'<p>计划重试时间 '+when(r.retryDue)+'</p>':"")+
 table("首次运行与自动重试",["次数","运行 ID","状态","入队时间"],attempts.map(a=>[
 Number(a.attempt)?"重试 "+esc(a.attempt):"首次运行",a.id===r.id?esc(a.id):button("run-detail",esc(a.id),a.id),badge(a.state),when(a.created)]));
}
function copyRowAction(c){
 if(c.enabled==="0"&&["queued","waiting","failed","succeeded"].includes(c.state))return "<small>复制任务已暂停</small>";
 if(c.state==="succeeded"&&c.busy==="1")return "<small>副本占用中，暂不能复核</small>";
 if(c.state==="succeeded")return button("recheck","复核副本",c.id);
 if(c.state==="waiting")return button("retry","立即复制",c.id);
 if(c.state==="failed")return button("retry",Number(c.checked)?"重试复核":"重试原版本",c.id);
 return "";
}
function copyDetailActions(c){
 if(c.enabled==="0"&&["queued","waiting","running"].includes(c.state))return '<p class="hint">复制任务已暂停。'+(c.state==="running"?"本次执行会继续。":"已有待办继续受保护，恢复任务后再执行。")+'</p>';
 if(c.state!=="failed")return "";
 const verify=Number(c.checked)>0;
 const message=verify?"复核失败。该副本已暂停用于恢复，请核对存储连接及已发布分卷的完整性。":"此副本尚未通过读回校验。重试时先核对目标发布记录，确认未发布后再从同一主版本复制。";
 const action=c.enabled==="0"?"复制任务已暂停，请先恢复任务。":
  ["admin","operator"].includes(data.me.Role)?button("copy-retry",verify?"重试复核":"重试原版本",c.id):"";
 const alternatives=verify&&data.me.Role==="admin"&&data.destinations?.some(d=>d.type==="隔离目录")?
  button("copy-alternatives","查找同版本副本",c.id):"";
 return '<p class="hint">'+message+action+alternatives+'</p>';
}
function copyStatus(c){
 const warning=readbackWarning(c.warningSince);
 if(c.state==="succeeded"&&c.warningSince)return warning;
 if(c.state==="succeeded"&&c.unavailable)return '<small class="bad">暂不可用于演练 · '+esc(c.unavailable)+'</small>';
 return badge(c.state)+warning;
}
function copyDetailHTML({copy:c,attempts}){
 return "<h3>"+esc(c.name)+" → "+esc(c.target)+" "+copyStatus(c)+"</h3>"+
 "<p>源版本 "+esc(c.origin)+" · 逻辑大小 "+size(c.bytes)+"</p>"+
 "<p>"+progress(c,activeCopy(c))+"</p><p>创建于 "+when(c.created)+" · 上次读回通过 "+when(c.checked)+"</p>"+
 copyDetailActions(c)+
 table("复制与复核记录",["次数 / 操作","开始 / 结束","限速 / 超时","状态","最后阶段 / 结果"],attempts.map(a=>[
  "第 "+esc(a.attempt)+" 次 · "+(a.kind==="verify"?"复核":"复制"),
  when(a.started)+"<small>"+when(a.ended)+"</small>",
  (a.rate==="0"?"不限速":esc(a.rate)+" KiB/s")+"<small>"+esc(a.hours)+" 小时</small>",
  badge(a.state),esc(a.phase)+"<small>"+esc(a.result)+"</small>"
 ]),Number(c.attempts)?"早期记录未保存每次执行的详情":"尚未开始复制")+
 '<p class="hint">累计 '+esc(c.attempts)+' 次，最多显示最近 50 条已记录的尝试。传输完成后仍需读回校验，请以最终状态为准。</p>';
}
async function updateRunDetail(watch){
 if(!watch||watch.pending||watch.submitting||runWatch!==watch||!dialog.open)return;
 watch.pending=true;
 try{
  const result=await api((watch.copy?"copies/":"runs/")+encodeURIComponent(watch.id));
  if(runWatch!==watch||!dialog.open||data?.me.CSRF!==watch.session)return;
  if(!watch.copy)watch.job=result.run.job;
  const html=watch.copy?copyDetailHTML(result):runDetailHTML(result);
  if(watch.submitting)return;
  if(watch.html!==html)$("#detail").innerHTML=html;
  watch.html=html;
  watch.active=result.attempts.some(active)||(watch.copy?activeCopy(result.copy):active(result.run));
  $("#dialogError").textContent="";
 }catch(e){
  if(runWatch!==watch||!dialog.open)return;
  if(e.status===403||e.status===404){
   runWatch=null;
   $("#detail").replaceChildren();
   $("#dialogError").textContent="记录不存在或权限已变更。";
  }else if(!watch.submitting){
   $("#dialogError").textContent="详情暂时不可用，正在重连。";
  }
 }finally{watch.pending=false}
}
function currentLog(watch){
 return watch&&logWatch===watch&&dialog.open&&watch.session===data?.me.CSRF;
}
function logError(watch,error){
 if(!currentLog(watch))return;
 if([401,403,404].includes(error.status)){
  logWatch=null;
  $("#detail").replaceChildren();
  $("#dialogError").textContent="记录不存在或权限已变更。";
 }else{
  $("#dialogError").textContent="日志暂时不可用，正在重连。"+(watch.loaded?"显示的是上次获取的日志。":"");
 }
}
async function logs(id){
 // The initial read can overlap polling, even for the very same run.
 const watch={id,session:data.me.CSRF,loaded:logWatch?.loaded};
 logWatch=watch;
 try{
  const rows=await api("runs/"+encodeURIComponent(id)+"/events");
  if(!currentLog(watch))return;
  $("#detail").innerHTML=table(id,["时间","运行事件"],rows.map(r=>[when(r.at),esc(r.message)]));
  watch.loaded=true;
  $("#dialogError").textContent="";
 }catch(e){logError(watch,e)}
}
let primaryRetentionRequest=0;
async function retention(id){
 const path="jobs/"+id+"/retention";
 const seq=++primaryRetentionRequest,from=page,filter=focusList,{CSRF,Role}=data.me;
 const current=()=>seq===primaryRetentionRequest&&page===from&&focusList===filter&&
  data?.me.CSRF===CSRF&&data?.me.Role===Role;
 let initial;
 try{initial=await api(path,"POST",{})}
 catch(err){if(current()&&!dialog.open)throw err;return}
 if(!current()||dialog.open)return;
 const job=data.jobs.find(j=>j.id===id);
 if(!job||job.archived==="1")throw Error("任务已变化，请刷新后重试");
 const admin=Role==="admin";
 const fields=retainFields;
 const inputs=Object.entries(fields).map(([key,title])=>`<label>${title}<input type="number" name="${key}" min="0" max="9999" required value="${initial.Policy[key]}"></label>`).join("");
 show("版本保留 · "+job.name,`<form id="policy">
 <p class="hint">当前策略按 ${esc(initial.Policy.Zone)} 取各规则的并集。候选版本至少保留 24 小时，可在版本页撤回并锁定。清理检查发现主池离线时，涉及该池的任务在恢复后重新计算 24 小时撤回期。恢复预览有效期间暂停清理。下载或恢复预览开始后，原清理时间撤销，重新成为候选时再等至少 24 小时。</p>
 <p class="hint" id="policyZoneChange" hidden></p>
 <div class="rules">${inputs}</div><label>自动清理<select name="mode"><option value="off">停用</option><option value="on" ${initial.Policy.Enabled?"selected":""}>启用</option></select></label>
 <button>预览变更</button></form><div id="preview"></div>`);
 const form=$("#policy");
 const preview=$("#preview");
 const active=()=>current()&&dialog.open&&form.isConnected;
 const display=view=>{
  const count=view.Versions.filter(d=>d.Candidate).length;
  const note=$("#policyZoneChange");
  note.hidden=!view.ScheduleZone||view.ScheduleZone===initial.Policy.Zone;
  note.textContent=note.hidden?"":`任务时区已改为 ${view.ScheduleZone}。请核对新时区下的保留结果，管理员保存后才生效。`;
  const canSave=admin&&(!view.ScheduleZone||view.ScheduleZone===view.Policy.Zone);
  preview.innerHTML=`<p class="hint">${view===initial?"当前策略":"变更预览"} · ${esc(view.Policy.Zone)} · ${count} 个候选，逻辑大小 ${size(view.LogicalBytes)}。硬链接共享空间，实际释放量未知。</p>`+
   table("按数据时间排列",["版本","保留或清理原因"],view.Versions.map(d=>[when(d.Time)+"<small>"+esc(d.ID)+"</small>",esc(d.Reason)]))+
   (canSave?`<button class="primary" id="apply">${view.Policy.Enabled?"保存并启用清理":"保存并停用清理"}</button>`:"");
  if(canSave)$("#apply").onclick=async e=>{
   if(!active()||form.inert)return;
   form.inert=true;
   e.target.disabled=true;
   try{
    await api(path,"POST",{Policy:view.Policy,Token:view.Token});
    if(active()){dialog.close();await refresh();toast("已保存保留策略")}
   }catch(err){if(active()){preview.replaceChildren();$("#dialogError").textContent=err.message}}
   finally{form.inert=false}
  };
 };
 let revision=0;
 form.oninput=()=>{revision++;preview.replaceChildren()};
 form.onsubmit=async e=>{
  e.preventDefault();
  if(!active()||form.inert)return;
  const request=++revision;
  preview.replaceChildren();
  const Policy={Enabled:form.elements.mode.value==="on"};
  for(const k in fields)Policy[k]=Number(form.elements[k].value);
  $("#dialogError").textContent="";
  try{
   const view=await api(path,"POST",{Policy});
   if(request===revision&&active())display(view);
  }catch(err){if(request===revision&&active())$("#dialogError").textContent=err.message}
 };
 display(initial);
}
function targetLock(t){
 return t.lockMode?"<small>Object Lock · "+esc(t.lockMode)+" · "+esc(t.lockDays)+" 天</small>":"";
}
function targetTable(targets){
 return table("副本目标",["名称 / 池标识","类型","剩余 / 总容量","连接与位置","操作"],targets.map(t=>[
  esc(t.label||t.id)+(t.label?"<small>"+esc(t.id)+"</small>":"")+"<small>"+esc(t.pool||"尚未登记")+"</small>",
  esc(({local:"本地盘",nas:"NAS",sftp:"SFTP",s3:"S3 兼容"})[t.type])+targetLock(t),
  targetSpace(t),
  esc(t.status)+"<small>"+when(t.checked)+"</small>",
  t.status==="正在探测"?"请稍候":t.pool?button("target","测试目标",t.id):button("registerPool","登记并测试",t.id,"primary")
 ]),"请在服务端通过 -targets 配置可登记的目标")+
 '<p class="hint">测试通过后 15 分钟内可创建副本。容量为探测时的数值。同设备副本无法防止整盘损坏。</p>';
}
function registerPool(id){
 const t=data.targets.find(t=>t.id===id);
 if(!t?.token)return toast("目标已变化，请刷新");
 show("登记副本目标 · "+id,`<form id="poolEditor">
  <p class="review">${esc(t.type)} · ${esc(id)}<small>确认服务端已为该目标分配专用空目录或全新前缀。</small></p>
  <p>${t.lockMode?targetLock(t)+"只读检查桶能力后写入池标识。登记和备份写入的对象可能无法提前删除，请核对保留期限与费用。":"将试写、读回并清理测试对象，成功后写入永久池标识。"}已有存储池请在服务端填写原池 ID。</p>
  <label>显示名称<input name="Name" required maxlength="40" value="${esc(t.label||id)}"></label>
  <label>输入目标标识 ${esc(id)} 确认<input name="Target" autocomplete="off" required></label>
  <button class="primary">确认登记并测试</button></form>`);
 const form=$("#poolEditor");
 form.onsubmit=async e=>{
  e.preventDefault();
  const payload=Object.fromEntries(new FormData(form));
  if(payload.Target!==id){$("#dialogError").textContent="目标标识不一致";return}
  const submit=form.querySelector("button");submit.disabled=true;
  try{
   const result=await api("targets/"+id+"/register","POST",{...payload,Token:t.token});
   if(form.isConnected)dialog.close();
   toast(result.message);
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false;await refresh()}
 };
}
const targetOption=t=>'<option value="'+esc(t.id)+'">'+esc(t.label||t.id)+' · '+esc(t.type)+(t.lockMode?' · '+esc(t.lockMode)+' '+esc(t.lockDays)+' 天':'')+' · '+esc(t.status)+(t.free!=null?' · 剩余 '+size(t.free):'')+'</option>';
function replicaEditor(id){
 const targets=data.targets.filter(t=>t.selectable==="true");
 if(!targets.length){page="pool";render();toast("请先在存储池中测试复制目标");return}
 show("创建副本 · "+data.jobs.find(j=>j.id===id).name,`<form id="replica">
  <p class="hint">先复制最近可用版本，之后逐份复制新发布的版本。每份副本都将全量读回，可能产生远端流量费用。</p>
  <label>复制目标<select name="Target">${targets.map(targetOption).join("")}</select></label>
  <label>复制计划（沿用主任务时区）<input name="Cron" placeholder="留空则在发布后复制，或填写五段 Cron"></label>
  <label>发布后复核<select name="Recheck"><option value="no">仅手动复核</option><option value="yes">每 30 天全量读回每份副本</option></select></label>
  <button class="primary">创建复制任务</button></form>`);
 $("#replica").onsubmit=async e=>{
  e.preventDefault();
  const submit=e.target.querySelector("button");submit.disabled=true;
  const body=Object.fromEntries(new FormData(e.target));body.Recheck=body.Recheck==="yes";
  body.Token=targets.find(t=>t.id===body.Target).pool;
  try{await api("jobs/"+id+"/replicas","POST",body);dialog.close();page="copies";focusList="";resetCopyHistory();await refresh()}
  catch(err){$("#dialogError").textContent=err.message}finally{submit.disabled=false}
 };
}
let hostGroupFilter="";
function hostLabels(hosts){
 return [...new Set(hosts.map(h=>h.group).filter(Boolean))].sort((a,b)=>a.localeCompare(b,"zh-CN"));
}
function hostGroupField(value=""){
 return `<label>分组（选填）<input name="HostGroup" value="${esc(value)}" list="hostLabels" maxlength="40" placeholder="输入或选择分组"></label>
 <datalist id="hostLabels">${hostLabels(data.hosts||[]).map(g=>'<option value="'+esc(g)+'"></option>').join("")}</datalist>`;
}
function hostTable(hosts,admin){
 const labels=hostLabels(hosts);
 if(hostGroupFilter&&!labels.includes(hostGroupFilter)&&hostGroupFilter!=="未分组")hostGroupFilter="";
 const visible=hosts.filter(h=>!hostGroupFilter||(h.group||"未分组")===hostGroupFilter);
 return '<label>按分组筛选<select id="hostFilter"><option value="">全部分组</option>'+[...labels,"未分组"].map(g=>'<option value="'+esc(g)+'" '+(g===hostGroupFilter?"selected":"")+'>'+esc(g)+'</option>').join("")+'</select></label>'+
 table("已登记来源",["名称","分组","来源标识","类型","最近检查","检查时间",...(admin?["操作"]:[])],visible.map(h=>[esc(h.name),esc(h.group||"未分组"),esc(h.id),esc(h.type),esc(h.probe||"未检查"),when(h.checked),...(admin?[button("probe","测试连接",h.id)+button("host-group","调整分组",h.id)]:[])]),"暂无符合条件的来源");
}
function editHostGroup(id){
 const h=data.hosts.find(x=>x.id===id);
 if(!h)return;
 show("调整分组 · "+h.name,'<form id="hostGroupForm">'+hostGroupField(h.group)+'<p class="hint">留空移出分组。分组仅用于整理来源，不改变账号权限。</p><button class="primary">保存分组</button></form>');
 const form=$("#hostGroupForm");
 form.onsubmit=async e=>{
  e.preventDefault();
  const submit=form.querySelector("button.primary");submit.disabled=true;
  try{
   const HostGroup=form.elements.HostGroup.value.trim();
   await api("hosts/"+id+"/group","PUT",{HostGroup,Token:h.groupToken||""});
   if(form.isConnected&&dialog.open){hostGroupFilter="";dialog.close();await refresh();toast("来源分组已更新")}
  }catch(e){toast(e.message)}finally{submit.disabled=false}
 };
}
function editor(job,id){
 const item=data.jobs.find(j=>j.id===id);
 const choices=job?data.hosts:data.available.map(id=>({name:id,id}));
 const host=choices.map(h=>`<option value="${esc(h.id)}" ${h.id===item?.host?"selected":""}>${esc(h.name)}</option>`).join("");
 const config=job?`<label>常用计划<select id="preset"><option value="">自定义</option><option value="0 2 * * *">每天 02:00</option><option value="0 */6 * * *">每 6 小时</option><option value="0 2 * * 1">每周一 02:00</option></select></label>
 <label>执行计划（分 时 日 月 周）<input name="Cron" required value="${esc(item?.cron||"0 2 * * *")}"></label>
 <label>计划时区<input name="Zone" required value="${esc(item?.zone||"Asia/Shanghai")}"></label>
 ${item?`<label>自动执行<select name="Enabled"><option value="no">停用</option><option value="yes" ${item.due==="0"?"":"selected"}>启用</option></select></label>`:""}
 <div class="hint">目标为本机存储池。停用计划后，在途任务继续执行。</div>`:"";
 show(job?"编辑计划":"登记主机",`<form id="editor">
 <div id="settings"><label>名称<input name="Name" maxlength="40" required value="${esc(item?.name)}"></label>
 <label>来源<select name="Host" required ${item?"disabled":""}>${host}</select></label>${config}${job?"":hostGroupField()}
 </div><div id="review" hidden></div>
 <button type="button" id="back" hidden>返回修改</button>
 <button type="submit" class="primary">${job?"下一步 · 核对计划":"保存"}</button></form>`);
 const form=$("#editor"),btn=form.querySelector("button.primary"),back=$("#back"),settings=$("#settings"),review=$("#review");
 let confirmed=null;
 if(job){
  const preset=$("#preset"),cron=form.elements.Cron;
  function syncPreset(){preset.value=Array.from(preset.options).some(o=>o.value===cron.value)?cron.value:""}
  syncPreset();cron.oninput=syncPreset;
  preset.onchange=()=>{if(preset.value)cron.value=preset.value;else cron.focus()};
  back.onclick=()=>{confirmed=null;settings.hidden=false;back.hidden=review.hidden=true;btn.textContent="下一步 · 核对计划";$("#dialogError").textContent=""};
 }
 form.onsubmit=async e=>{
  e.preventDefault();
  const payload=Object.fromEntries(new FormData(e.target));
  if(item){payload.Host=item.host;payload.Enabled=payload.Enabled==="yes"}
  btn.disabled=true;back.disabled=true;
  try{
   if(job&&!confirmed){
    const info=await api("jobs/preview"+(item?"?job="+encodeURIComponent(item.id):""),"POST",payload);
    if(!form.isConnected||!dialog.open)return;
    const host=choices.find(h=>h.id===payload.Host);
    review.innerHTML=`<section class="review"><h2>${esc(payload.Name)}</h2><p>${esc(host.name)} · ${esc(host.type)}</p>
     <p>来源上次检查 · ${esc(info.probe||"未检查")} ${when(info.checked)}</p>
     <p>主池 · ${esc(info.primary||"默认主池")}</p>
     ${planCapacityHTML(info)}
     <h3>启用后预计执行时间 · ${esc(payload.Zone)}</h3>
     <ol>${info.times.map(t=>"<li>"+esc(t)+"</li>").join("")}</ol>
     <p>${payload.Enabled?"保存后按计划运行":"保存后计划停用，可手动执行"}</p></section>`;
    confirmed=payload;settings.hidden=true;review.hidden=back.hidden=false;
    btn.textContent="确认保存";$("#dialogError").textContent="";return;
   }
   await api(job?"jobs"+(id?"/"+id:""):"hosts",id?"PUT":"POST",confirmed||payload);
   if(form.isConnected&&dialog.open){dialog.close();focusList="";page=job?"jobs":"hosts";await refresh();toast("已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}finally{btn.disabled=false;back.disabled=false}
 };
}
document.addEventListener("click",async e=>{
 const btn=e.target.closest("[data-do]");
 if(!btn)return;
 const {do:op,id}=btn.dataset;
 btn.disabled=true;
 try{
  if(op.startsWith("archive-")){await archiveCommand(op,id);return}
  if(op.startsWith("backfill-")){await backfillCommand(op,id);return}
  if(op.startsWith("task-")){await taskCalendarCommand(op,id);return}
  if(op==="host-group"){editHostGroup(id);return}
  if(op==="diagnose"||op.startsWith("diagnostic-")){await diagnosticCommand(op,id);return}
  if(op.startsWith("risk-")){await riskCommand(op,id);return}
  if(op==="page"||op==="focus"||op==="history"||op==="eventJob"){
   focusList=op==="focus"&&["active","unprotected"].includes(id)?id:"";
   page=op==="history"?"versions":focusList==="active"?"runs":focusList==="unprotected"?"jobs":id;
   if(page==="copies")resetCopyHistory();
   if(page==="notices")resetNoticeHistory();
   if(op==="history"){historyQuery=new URLSearchParams({job:id}).toString();historyCursors=[""];$("#filters").replaceChildren()}
   if(op==="eventJob"){page="events";eventQuery=new URLSearchParams({job:id}).toString();eventCursors=[""];$("#filters").replaceChildren()}
   if(page==="runs"&&focusList==="active"){runQuery="status=active";runCursors=[""];$("#filters").replaceChildren()}
   if(page==="runs"||page==="audit"||page==="versions"||page==="events"||page==="incidents"){versionFilters();await refreshHistory()}
   else{render();await refresh()}
   return;
  }
  if(page==="copies"&&["copy-range","copy-prev","copy-next"].includes(op)){await copyHistoryCommand(op,id);return}
  if(page==="audit"&&op.startsWith("audit-")){await auditCommand(op);return}
  if(page==="runs"&&["clearFilters","nextRuns","prevRuns"].includes(op)){
   if(op==="clearFilters"){runQuery="";runCursors=[""];focusList="";$("#filters").replaceChildren();versionFilters()}
   if(op==="prevRuns"&&runCursors.length>1)runCursors.pop();
   if(op==="nextRuns"&&data.nextRun)runCursors.push(data.nextRun);
   await refreshHistory();return;
  }
  if(page==="events"&&["clearFilters","prevEvents","nextEvents"].includes(op)){
   if(op==="clearFilters"){eventQuery="";eventCursors=[""];$("#filters").replaceChildren();versionFilters()}
   if(op==="prevEvents"&&eventCursors.length>1)eventCursors.pop();
   if(op==="nextEvents"&&data.nextEvent)eventCursors.push(data.nextEvent);
   await refreshHistory();return;
  }
  if(page==="versions"&&(op==="prevDeliveries"||op==="nextDeliveries")){
   if(op==="prevDeliveries"&&deliveryCursors.length>1)deliveryCursors.pop();
   if(op==="nextDeliveries"&&data.nextDelivery)deliveryCursors.push(data.nextDelivery);
   const pending=refreshHistory(),current=generation;
   await pending;
   if(current===generation)$("#deliveryHistory")?.scrollIntoView?.();
   return;
  }
  if(page==="versions"&&(op==="clearFilters"||op==="prevVersions"||op==="nextVersions")){
   if(op==="clearFilters"){historyQuery="";historyCursors=[""];$("#filters").replaceChildren();versionFilters()}
   if(op==="prevVersions"&&historyCursors.length>1)historyCursors.pop();
   if(op==="nextVersions"&&data.nextVersion)historyCursors.push(data.nextVersion);
   await refreshHistory();return;
  }
  if(op.startsWith("incident-")||(page==="incidents"&&op==="clearFilters")){await incidentCommand(op,id);return}
  if(op==="reminders-edit"){reminderEditor();return}
  if(["notice-range","notice-prev","notice-next"].includes(op)){await noticeHistoryCommand(op,id);return}
  if(op==="notice-detail"){await openNoticeDetail(id);return}
  if(op.startsWith("notice-")){
   if(op!=="notice-ack"&&!confirm("确认向已配置的外部渠道发送"+(op==="notice-test"?"测试消息":"这条通知")+"？"))return;
   await api("notices/"+id+"/"+op.slice(7),"POST",{});await refresh();toast(op==="notice-ack"?"已认领告警":"通知已加入队列");return;
  }
  if(op==="close"){dialog.close();return}
  if(op==="logout"){await api("sessions/current","DELETE");signedOut();return}
  if(op.startsWith("account-")){await accountCommand(op.slice(8),id);return}
  if(op==="connection"){connectionEditor(id);return}
  if(op==="settings-edit"||op==="settings-revert"){settingsEditor(id);return}
  if(op==="report-reset"){reportQuery="";await refresh();return}
  if(op==="report-csv"||op==="report-json"){downloadReport(op.slice(7),data.report);return}
  if(op.startsWith("template-")){templateCommand(op.slice(9),id);return}
  if(op.startsWith("inspection-")){await inspectionCommand(op,id);return}
  if(op.startsWith("drill-")){await drillCommand(op,id);return}
  if(op==="job-filter"){focusList=id;render();return}
  if(op==="job"&&!id){jobWizard();return}
  if(op==="cleanup-list"){await cleanupList(id);return}
  if(op==="replica-retention"){await replicaRetentionEditor(id);return}
  if(op==="freshness"){await freshnessEditor(id);return}
  if(op==="plan-options"){await planOptionsEditor(id);return}
  if(op==="flow"){await flowEditor(id);return}
  if(op==="lifecycle"){await managePlan(id);return}
  if(op==="job-notifications"){jobNotifications(id);return}
  if(op==="host"||op==="job"){editor(op==="job",id);return}
  if(op==="retention"){await retention(id);return}
  if(op==="restore"){restoreEditor(id);return}
  if(op==="dismiss-delivery"){deliveryWarnings.delete(id);renderDeliveryWarnings();return}
  if(op==="check-delivery"){await checkDelivery(id);return}
  if(op==="details"||op==="rollback"){deliveryDialog(id,op==="rollback");return}
  if(op==="replica-filter"){focusList=focusList==="replica-alert"?"":"replica-alert";render();return}
  if(op==="replica-freshness"){replicaFreshnessEditor(data.replicas.find(r=>r.id===id));return}
  if(op==="replica-catch-up"){await replicaCatchUp(data.replicas.find(r=>r.id===id));return}
  if(op==="replicate"){replicaEditor(id);return}
  if(op==="registerPool"){registerPool(id);return}
  if(op==="primary-probe"){
   toast("正在检测主池…");
   try{const result=await api("primaries/"+id+"/probe","POST",{});toast(result.Message)}finally{await refresh()}
   return;
  }
  if(op==="target"){try{const result=await api("targets/"+id+"/probe","POST",{});toast(result.message)}finally{await refresh()}return}
  if(op==="recheck"){await api("copies/"+id+"/verify","POST",{});await refresh();return}
  if(["pause","resume","retry","abandon"].includes(op)){
   const body={};
   if(op==="abandon"){
    body.Origin=data.copies.find(c=>c.id===id).origin;
    if(!confirm("放弃复制 "+body.Origin+" 并解除此次清理保护？"))return;
   }
   if(op==="pause"&&!confirm("暂停后停止接收和启动复制，解除积压、过期和缺失提醒。已有待办继续受保护，正在运行的复制会继续。恢复后可手动补复制最新版本。"))return;
   await api((["pause","resume"].includes(op)?"replicas/":"copies/")+id+"/"+op,"POST",body);
   await refresh();return;
  }
  if(["hold","review","unlock"].includes(op)){guardDialog(op,id);return}
  if(["verify","lock"].includes(op)){
   await api("versions/"+id+"/"+op,"POST",{});
   await refresh();toast(op==="verify"?"已申请读回校验":"已更新保护状态");return;
  }
  if(op==="copy-alternatives"){
   const watch=runWatch;
   if(!watch?.copy||watch.id!==id||watch.submitting||data.me.Role!=="admin")return;
   await openCopyAlternatives(id,watch);
   return;
  }
  if(op==="run-again"||op==="copy-retry"){
   const watch=runWatch,copy=op==="copy-retry";
   if(!watch||watch.submitting)return;
   if(copy?(!watch.copy||watch.id!==id):(watch.copy||watch.job!==id||!confirmFlow(id)))return;
   watch.submitting=true;
   try{
    const result=await api(copy?"copies/"+id+"/retry":"jobs/"+id+"/runs","POST",{});
    if(runWatch!==watch||!dialog.open||data?.me.CSRF!==watch.session)return;
    $("#detail").textContent="读取中…";
    runWatch={id:copy?id:result.id,copy,session:watch.session,active:true};
    await updateRunDetail(runWatch);
   }catch(error){
    if(runWatch===watch&&dialog.open){
     if(error.status&&error.status<500&&error.status!==408)watch.submitting=false;
     $("#dialogError").textContent=watch.submitting?"未确认提交结果，请关闭窗口并核对运行记录。":error.message;
    }
   }
   return;
  }
  if(op==="run-version"){
   const job=runWatch?.job;
   if(!job)return;
   dialog.close();focusList="";page="versions";
   historyQuery=new URLSearchParams({job,q:id,status:"ready"}).toString();historyCursors=[""];
   $("#filters").replaceChildren();versionFilters();await refreshHistory();return;
  }
  if(op==="run-detail"||op==="copy-detail"){
   const copy=op==="copy-detail";
   logWatch=null;
   if(!dialog.open)show(copy?"复制详情":"运行详情","读取中…");
   else{$("#detail").textContent="读取中…";$("#dialogError").textContent=""}
   runWatch={id,copy,session:data.me.CSRF,active:true};
   await updateRunDetail(runWatch);
   return;
  }
  if(op==="log"){show("运行日志","读取中…");await logs(id);return}
  if(op==="run"&&!confirmFlow(id))return;
  if(op==="cancel"&&!confirm("确认取消本次运行？已发布的版本会保留。"))return;
  const path={run:"jobs/"+id+"/runs",cancel:"runs/"+id+"/cancel",probe:"hosts/"+id+"/probe"}[op];
  const result=await api(path,"POST",{});
  if(op==="run"){page="runs";focusList="";runQuery="";runCursors=[""];$("#filters").replaceChildren()}
  toast(result.message||(op==="run"?"已提交，重复触发将合并":"已请求取消"));
  await refresh();
 }catch(err){
  if(dialog.open&&(op==="copy-alternatives"||op.startsWith("archive-")||op.startsWith("incident-")||op.startsWith("task-")||op.startsWith("backfill-")))$("#dialogError").textContent=err.message;
  else toast(err.message);
 }finally{btn.disabled=["run-again","copy-retry"].includes(op)&&Boolean(runWatch?.submitting)}
});
$("#login").onsubmit=async e=>{
 e.preventDefault();
 const btn=$("#login button");
 btn.disabled=true;$("#error").textContent="";
 try{
  await api("sessions","POST",Object.fromEntries(new FormData(e.target)));
  e.target.reset();await refresh();
 }catch(err){$("#error").textContent=err.message}finally{btn.disabled=false}
};
refresh();
