"use strict";

function replicaWarnings(r){
 return [r.gap,r.lag,r.expired,r.difference,r.readback,r.unavailable].filter(Boolean);
}

function replicaNotice(k){
 if(/^readback-\d+$/.test(k))return "副本文件读回失败 · #"+k.slice(9);
 const categories={lag:"副本积压",expired:"副本时效",gap:"最新版本未复制",difference:"主副本记录不一致"};
 const match=/^replica-(lag|expired|gap|difference)-(.+)$/.exec(k);
 if(!match)return "";
 const target=data?.replicas?.find(r=>r.id===match[2])?.target;
 return categories[match[1]]+" · "+(target||match[2]);
}

function replicaHealth(r){
 let status="";
 if(!r.sourceOrigin)status="暂无可用主版本";
 else if(r.mismatch===r.sourceOrigin)status="请核对最新主版本";
 else if(r.sourceState==="unverified")status="最新版本待整版复核";
 else if(r.sourceIssue)status="最新版本 · "+r.sourceIssue;
 else if(r.unavailable&&r.sourceState==="succeeded")status="最新版本暂不可用于演练";
 else if(r.latestOrigin===r.sourceOrigin&&r.sourceState==="succeeded")status="最新版本已读回通过";
 else if(r.sourceState)status="最新版本 · "+(labels[r.sourceState]||r.sourceState);
 else if(r.enabled==="0")status="暂停中";
 return (status?"<small>"+esc(status)+"</small>":"")+
  (["queued","running"].includes(r.latestState)?"<small>复核待完成，暂列上次读回结果</small>":"")+
  (r.lastChecked?"<small>上次读回 "+when(r.lastChecked)+"</small>":"")+
  (r.dataDeadline?"<small>数据截止 "+when(r.dataDeadline)+"</small>":"")+
  replicaWarnings(r).map(msg=>'<small class="bad">'+esc(msg)+'</small>').join("")+
  (r.mismatch?"<small>异常源版本 "+esc(r.mismatch)+"</small>":"");
}

function replicaPending(r){
 return esc(r.pending)+" 份 · "+size(r.bytes)+
  (r.oldest?"<small>最早入队 "+when(r.oldest)+"</small>":"")+
  (r.lagDeadline?"<small>积压截止 "+when(r.lagDeadline)+"</small>":"");
}

function replicaFreshnessEditor(r){
 show("副本时效 · "+r.name+" → "+r.target,`<form id="replicaLimits">
 <label>积压时限（小时）<input name="LagHours" type="number" min="1" max="8760" required value="${esc(r.lagHours)}"></label>
 <p class="hint">从最早未完成的首次复制入队时计时，含等待计划、传输和失败重试。定时复制请预留等待时间。</p>
 <label>数据时限（小时）<input name="MaxHours" type="number" min="0" max="8760" required value="${esc(r.maxHours)}"></label>
 <p class="hint">0 跟随主任务的时限，主计划停用时不检查数据年龄。1 至 8760 从副本数据时间固定计时，复核不延长时限。暂停复制期间只检查记录差异。</p>
 <button class="primary">保存副本时效</button></form>`);
 const form=$("#replicaLimits"),submit=form.querySelector("button");
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  submit.disabled=true;
  try{
   const {LagHours,MaxHours}=form.elements;
   const ReplicaLimits={LagHours:Number(LagHours.value),MaxHours:Number(MaxHours.value)};
   await api("replicas/"+r.id+"/freshness","POST",{Token:r.revision,ReplicaLimits});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("副本时效已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}

async function replicaCatchUp(r){
 if(!r?.gap||!r.sourceOrigin)throw Error("待补版本已变化，请刷新");
 if(!confirm("确认立即将最新主版本加入复制队列？\n"+r.name+" → "+r.target+"\n源版本 "+r.sourceOrigin+"\n仅补这一版，不等待复制计划。"))return;
 await api("replicas/"+r.id+"/catch-up","POST",{Origin:r.sourceOrigin});
 await refresh();
 toast("已加入复制队列，请等待目标读回通过");
}
