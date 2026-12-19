"use strict";

const drillLocation=r=>r.replica?"副本 · "+r.target:"主池";
const drillKey=p=>p.replica?"replicas/"+p.replica:"jobs/"+p.job;

function drillsPage(d){
 const admin=d.me.Role==="admin",write=admin||d.me.Role==="operator";
 const jobs=new Map(d.jobs.map(j=>[j.id,j]));
 const plans=d.drillPlans.map(p=>{
  const j=jobs.get(p.job);
  const key=drillKey(p);
  return [esc(j.name)+"<small>"+esc(j.host)+"</small>",esc(drillLocation(p)),
   (p.days==="0"?"定期演练已关闭":"每 "+esc(p.days)+" 天")+"<small>下次 "+when(p.due)+"</small>",
   esc(p.samples)+" 个文件 · "+esc(p.mib)+" MiB",when(p.replica?p.lastDrill:j.lastDrill),
   (p.active?badge(p.active):write?button("drill-run","立即演练",key):"—")+
    (admin?button("drill-plan","设置计划",key):"")];
 });
 const history=d.drills.map(r=>{
  const report=r.report?JSON.parse(r.report):null;
  const sample=report?.Selected?report.Restored+" / "+report.Selected+" 个文件<small>选中 "+size(report.Bytes)+"</small>":"—";
  return [esc(r.name)+"<small>"+esc(r.actor)+"</small>",esc(drillLocation(r)),when(r.started||r.created)+"<small>"+esc(r.version||"尚未选定版本")+"</small>",
   badge(r.state)+"<small>"+esc(r.phase)+"</small>"+(r.state==="running"?'<progress aria-label="演练执行中"></progress>':""),
   sample,r.elapsed&&r.state!=="interrupted"?esc(r.elapsed)+" ms":"—",r.ended?button("drill-report","查看报告",r.id):"—"];
 });
 return '<p class="hint">每个位置独立全量校验并抽样恢复。副本演练只读该目标已发布的版本，不访问业务源或主池。请核对报告中的版本是否满足恢复要求。</p>'+
  table("按位置演练",["任务 / 来源","演练位置","计划","抽样上限","最近通过","操作"],plans,"请先创建备份任务")+
  table("演练记录 · 最近 100 条",["任务 / 触发者","演练位置","时间 / 版本","结果","读回通过 / 抽样","总耗时","报告"],history,"尚无演练记录");
}

function showDrillReport(r){
 const report=r.report?JSON.parse(r.report):null;
 const rows=[["任务",esc(r.name)],["演练位置",esc(drillLocation(r))],["演练 ID",esc(r.id)],["版本 ID",esc(r.version||"—")],
  ["触发者",esc(r.actor)],["开始 / 结束",when(r.started)+"<small>"+when(r.ended)+"</small>"],["结果",badge(r.state)+" "+esc(r.phase)]];
 if(report?.Digest){
  rows.push(["版本清单摘要",esc(report.Digest)],["版本数据量",size(report.TotalBytes)],
   ["符合上限 / 普通文件",report.Eligible+" / "+report.Files],
   ["读回通过 / 选中",report.Restored+" / "+report.Selected+" 个文件"],
   ["选中数据量",size(report.Bytes)],["属性差异",report.Warnings+" 项"],
   ["全量校验 / 隔离恢复",report.VerifyMS+" ms / "+report.RestoreMS+" ms"]);
 }
 if(r.elapsed&&r.state!=="interrupted")rows.push(["总耗时",esc(r.elapsed)+" ms"]);
 show("恢复演练报告",table(drillLocation(r)+" 抽样恢复",["项目","记录"],rows)+
  '<p class="hint">结果仅覆盖文件级恢复。数据库导入、虚拟机启动及业务可用性需独立演练。</p><button id="saveDrill" class="primary">下载 JSON 报告</button>');
 $("#saveDrill").onclick=()=>{
  const a=document.createElement("a");
  a.href=URL.createObjectURL(new Blob([JSON.stringify({...r,report,scope:r.replica?"replica-file-sample":"primary-file-sample",algorithm:"SHA-256"},null,2)],{type:"application/json"}));
  a.download="drill-"+r.id+".json";a.click();
  setTimeout(()=>URL.revokeObjectURL(a.href),1000);
 };
}

async function drillCommand(op,id){
 if(op==="drill-report")return showDrillReport(data.drills.find(r=>r.id===id));
 const p=data.drillPlans.find(r=>drillKey(r)===id),job=data.jobs.find(j=>j.id===p.job);
 const label=job.name+" · "+drillLocation(p);
 if(op==="drill-run"){
  if(!confirm("确认演练「"+label+"」？将全量读取该位置的最新可用版本，隔离恢复最多 "+p.samples+" 个文件，总计不超过 "+p.mib+" MiB。"))return;
  await api(id+"/drills/run","POST",{});
  await refresh();toast("已提交演练，重复请求会合并");return;
 }
 show("演练计划 · "+label,'<form id="drillPlan">'+
  '<label>间隔天数（0 关闭定期演练）<input type="number" required name="Days" min="0" max="365" value="'+esc(p.days)+'"></label>'+
  '<label>最多抽取文件数<input type="number" required name="Samples" min="1" max="100" value="'+esc(p.samples)+'"></label>'+
  '<label>抽样总量上限（MiB）<input type="number" required name="MiB" min="1" max="4096" value="'+esc(p.mib)+'"></label>'+
  '<p class="hint">周期从保存时重新计算。暂停备份或复制不会关闭演练，已排队的演练继续。</p><button class="primary">保存计划</button></form>');
 const form=$("#drillPlan");
 form.onsubmit=async e=>{
  e.preventDefault();
  const btn=form.querySelector("button");
  btn.disabled=true;
  try{
   const Drill=Object.fromEntries([...new FormData(form)].map(([k,v])=>[k,Number(v)]));
   await api(id+"/drills/plan","POST",{Drill});
   if(form.isConnected)dialog.close();
   await refresh();toast("已保存演练计划");
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{btn.disabled=false}
 };
}
