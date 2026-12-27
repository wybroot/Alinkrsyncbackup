"use strict";

let inspectionJob="";
const inspectionKey=p=>p.replica?"replicas/"+p.replica:"jobs/"+p.job;
const inspectionLocation=p=>p.target?"副本 · "+p.target:"主池";
function inspectionResult(r){
 if(r.state==="blocked")return '<span class="tag failed">未能校验</span>';
 if(r.state==="interrupted")return "已中断";
 if(r.state!=="running")return badge(r.state);
 const pct=Number(r.bytes)>0?Math.min(100,Math.floor(Number(r.done)*100/Number(r.bytes))):null;
 return badge("running")+'<progress aria-label="读回进度" max="100" '+(pct===null?"":'value="'+pct+'"')+'></progress>'+
  '<small>'+(pct===null?"":pct+"% · ")+size(r.done)+" / "+size(r.bytes)+(pct===100?" · 等待最终核对":"")+'</small>';
}

function inspectionsPage(d){
 const admin=d.me.Role==="admin",write=admin||d.me.Role==="operator";
 const plans=d.inspectionPlans,history=d.inspections||[],issues=d.inspectionIssues||[];
 const count=field=>plans.reduce((n,p)=>n+Number(p[field]),0);
 const jobs=d.jobs.map(j=>'<option value="'+esc(j.id)+'" '+(inspectionJob===j.id?"selected":"")+'>'+esc(j.name)+'</option>').join("");
 const filters='<label>查看任务<select id="inspectionJob"><option value="">全部授权任务</option>'+jobs+'</select></label>';
 const stats='<div class="stats">'+[["主池及副本版本",count("total")],["已申请或复核中",count("pending")],["正在巡检",history.filter(r=>r.state==="running").length],["当前异常",count("failed")]].map(([label,n])=>'<article><small>'+label+'</small><strong>'+n+'</strong></article>').join("")+'</div>';
 const rows=plans.map(p=>{
  const key=inspectionKey(p),paused=p.enabled==="0";
  const due=paused?"复制已暂停":p.days==="0"?"仅手动复核":!p.next?"—":Number(p.next)*1000<=Date.now()?"已到期":when(p.next);
  return [esc(p.name)+"<small>"+esc(inspectionLocation(p))+"</small>",esc(p.total)+" 份 · "+size(p.bytes),
   (p.days==="0"?"关闭定期复核":"每 "+esc(p.days)+" 天")+"<small>最早到期 · "+due+"</small>",
   esc(p.pending)+" / "+esc(p.failed),...(write?[(paused||p.total==="0"?"":button("inspection-run","全量巡检",key))+(admin?button("inspection-plan","调整周期",key):"")]:[])];
 });
 const review=issues.map(r=>[esc(r.name)+"<small>"+esc(inspectionLocation(r))+"</small>",esc(r.origin),when(r.checked),esc(r.message),
  ...(write?[r.enabled==="0"?"请先恢复复制":r.copy?button("retry","重新复核",r.copy):button("verify","重新校验",r.origin)]:[])]);
 const log=history.map(r=>[esc(r.name)+"<small>"+esc(inspectionLocation(r))+"</small>",when(r.started)+"<small>"+esc(r.reason)+"</small>",
  esc(r.origin)+"<small>"+size(r.bytes)+"</small>",inspectionResult(r)+"<small>"+esc(r.phase)+"</small>",
  r.ended?button("inspection-report","查看报告",r.id):"—"]);
 return filters+stats+'<p class="hint">按版本独立计算到期时间。全量巡检逐个读回已发布版本，可能产生远端流量费用。初次复制和恢复演练另行记录。</p>'+
  table("巡检位置",["任务 / 位置","版本 / 逻辑大小","周期 / 最早到期","待检 / 异常",...(write?["操作"]:[])],rows)+
  (issues.length?table("待处理异常 · 最多 100 条",["任务 / 位置","源版本","最近检查或通过时间","状态",...(write?["操作"]:[])],review):"")+
  table("巡检记录 · 最近 100 条",["任务 / 位置","开始时间 / 触发方式","源版本","结果 / 进度","报告"],log);
}

function inspectionReport(r){
 const doc={...r,location:inspectionLocation(r),elapsedSeconds:Math.max(0,Number(r.ended)-Number(r.started))};
 show("巡检报告",table("全量读回",["项目","记录"],[
  ["任务 / 位置",esc(r.name)+" · "+esc(doc.location)],["源版本",esc(r.origin)],["清单摘要",esc(r.digest)],
  ["版本逻辑大小",size(r.bytes)],["开始 / 结束",when(r.started)+"<small>"+when(r.ended)+"</small>"],
  ["用时",doc.elapsedSeconds+" 秒"],["结果",inspectionResult(r)+" "+esc(r.phase)]
 ])+'<button id="inspectionDownload" class="primary">下载 JSON 报告</button>');
 $("#inspectionDownload").onclick=()=>{
  const a=document.createElement("a");
  a.href=URL.createObjectURL(new Blob([JSON.stringify(doc,null,2)],{type:"application/json"}));
  a.download="inspection-"+r.id+".json";a.click();setTimeout(()=>URL.revokeObjectURL(a.href),60000);
 };
}

function inspectionSummary(result){
 return "新加入巡检队列 "+result.count+" 份"+(Number(result.skipped)>0?"，跳过占用中的副本 "+result.skipped+" 份，相关操作结束后可重新申请":"");
}

async function inspectionCommand(op,id){
 if(op==="inspection-report"){
  const r=data.inspections.find(x=>x.id===id);
  if(r?.ended)inspectionReport(r);
  return;
 }
 const p=data.inspectionPlans.find(x=>inspectionKey(x)===id);
 const location=p.name+" · "+inspectionLocation(p);
 if(op==="inspection-run"){
  if(!confirm("确认全量巡检「"+location+"」？共 "+p.total+" 份，逻辑大小 "+size(p.bytes)+"。重复申请合并，已失败的副本需单独重试。"+(p.replica?"恢复、目录复查、批量读回或清理中的副本会跳过。":"")))return;
  const result=await api(id+"/inspections/run","POST",{});
  await refresh();toast(inspectionSummary(result));return;
 }
 show("调整巡检周期 · "+location,'<form id="inspectionPlan"><label>间隔天数'+(p.replica?"（0 关闭定期复核）":"")+
  '<input type="number" required min="'+(p.replica?0:1)+'" max="365" name="Days" value="'+esc(p.days)+'"></label>'+
  '<p class="hint">每份版本按上次检查时间计算。缩短间隔可能立即触发大量读回。变更不取消已排队的巡检。</p><button class="primary">保存周期</button></form>');
 const form=$("#inspectionPlan");
 form.onsubmit=async e=>{
  e.preventDefault();
  const btn=form.querySelector("button");btn.disabled=true;
  try{
   await api(id+"/inspections/plan","POST",{InspectionDays:Number(form.elements.Days.value)});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("已更新巡检周期")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{btn.disabled=false}
 };
}
