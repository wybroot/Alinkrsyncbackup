"use strict";

function replicaUsage(r){
 const limit=Number(r.warnMiB||0)*1048576;
 const warning=limit&&Number(r.used)>=limit;
 return size(r.used)+(limit?`<small class="${warning?"bad":""}">${warning?"已达预警值":"预警值"} · ${size(limit)}</small>`:"");
}
function targetSpace(t){
 if(t.free==null||!Number(t.total))return "未报告";
 const ratio=Number(t.free)/Number(t.total);
 return size(t.free)+" / "+size(t.total)+(t.selectable==="true"&&ratio<=0.1?'<small class="bad">剩余空间不超过 10%</small>':"");
}
function replicaLockDates(d,mode){
 if(!mode&&!d.LockedThrough)return "—";
 const whole=d.ProtectedUntil?when(d.ProtectedUntil):"未知，请复核";
 const latest=d.LockedThrough&&d.LockedThrough!==d.ProtectedUntil?"<small>最晚记录 "+when(d.LockedThrough)+"</small>":"";
 return "整份 "+whole+latest;
}
function replicaForecast(v){
 const limit=v.Policy.WarnMiB*1048576;
 return `<p>已核验 ${size(v.Used)} · 待首次核验 ${size(v.Pending)}</p>
 ${limit&&v.Used>=limit?'<p class="alert">已达到逻辑容量预警值</p>':""}
 <p class="review">超出保留范围 · ${v.Candidates} 份 · ${size(v.CandidateBytes)}</p>
 <p class="hint">此处只预览，不会删除副本。逻辑大小不含存储开销或失败残留。${v.Mode?"整份期限取上次成功核验时所有分卷、索引和提交记录中最早的到期时间。最晚记录只用于清理保护。":""}</p>`+
 table("副本保留明细",["数据时间 / 版本","逻辑大小","上次核验","对象锁截止","判定依据"],v.Versions.map(d=>[
 when(d.DataTime)+"<small>"+esc(d.Origin)+"</small>",size(d.Bytes),when(d.Checked),
 replicaLockDates(d,v.Mode),
 (d.Candidate?"候选":"保留")+"<small>"+esc(d.Reason)+"</small>"
 ]),"还没有副本记录");
}
// Both actions start on the copies page and share a dialog. A slow response
// must not replace a newer selection or an open confirmation.
let retentionRequest=0;
async function loadReplicaRetention(id){
 const seq=++retentionRequest,csrf=data.me.CSRF,filter=focusList;
 const current=()=>seq===retentionRequest&&page==="copies"&&focusList===filter&&!dialog.open&&
  data?.me.Role==="admin"&&data.me.CSRF===csrf;
 const path="replicas/"+id+"/";
 try{
  const view=await api(path+"retention","POST",{});
  if(!current())return;
  const replica=data.replicas?.find(r=>r.id===id);
  if(!replica||replica.target!==view.Target)throw Error("复制任务已变化，请刷新后重试");
  return {view,replica,path};
 }catch(err){if(current())throw err}
}
async function replicaRetentionEditor(id){
 const loaded=await loadReplicaRetention(id);
 if(!loaded)return;
 const {view:initial,replica,path}=loaded;
 const p=initial.Policy;
 show("副本保留与预警 · "+replica.name+" → "+initial.Target,`<form id="replicaRetention">
 <label>保留方式<select name="Enabled"><option value="no">保留全部</option><option value="yes" ${p.Enabled?"selected":""}>按规则预览清理候选</option></select></label>
 <div class="rules"><label>最近份数<input type="number" name="Recent" required min="1" max="9999" value="${p.Recent}"></label>
 <label>保留天数<input type="number" name="Days" required min="0" max="3650" value="${p.Days}"></label>
 <label>预警值（MiB）<input type="number" name="WarnMiB" required min="0" max="1099511627776" value="${p.WarnMiB}"></label></div>
 <p class="hint">最近份数和保留天数取并集。预警值设为 0 关闭预警。重新保存会停止本条复制任务尚在等待的清理申请。</p>
 <button class="primary">预览变更</button><div id="replicaForecast">${replicaForecast(initial)}</div></form>`);
 const form=$("#replicaRetention"),button=form.querySelector("button"),preview=$("#replicaForecast");
 let checked=null;
 form.oninput=()=>{checked=null;preview.innerHTML="";button.textContent="预览变更";$("#dialogError").textContent=""};
 form.onsubmit=async e=>{
  e.preventDefault();
  if(button.disabled)return;
  const fields=new FormData(form),ReplicaPolicy={Enabled:fields.get("Enabled")==="yes"};
  for(const key of ["Recent","Days","WarnMiB"])ReplicaPolicy[key]=Number(fields.get(key));
  button.disabled=true;
  const inputs=form.querySelectorAll("input,select");
  inputs.forEach(el=>el.disabled=true);
  try{
   const result=await api(path+"retention","POST",{ReplicaPolicy,Token:checked?.Token});
   if(!form.isConnected||!dialog.open)return;
   if(checked){dialog.close();await refresh();toast("已保存副本保留和预警规则");return}
   checked=result;preview.innerHTML=replicaForecast(result);
   button.textContent="确认保存规则 · 不删除副本";
  }catch(err){if(form.isConnected){form.oninput();$("#dialogError").textContent=err.message}}
  finally{button.disabled=false;inputs.forEach(el=>el.disabled=false)}
 };
}

function cleanupTable(view,enabled){
 const local=["local","nas"].includes(view.Driver)&&!view.Mode;
 if(!local)return '<p>当前仅支持本地盘和 NAS。该目标仍可使用保留预览。</p>';
 return '<p class="hint">只清理单份副本。申请后至少等待 24 小时，进入删除阶段前可撤销。到期时将读回待清理副本和较新的保留副本。</p>'+
 (!enabled?'<p class="alert">复制任务已暂停，不能申请清理。</p>':"")+
 table("已保存规则下的副本",["版本 / 数据时间","逻辑大小","判定与状态","操作"],view.Versions.map((d,i)=>{
  const waiting=d.Cleanup==="waiting",running=d.Cleanup==="deleting",blocked=d.Cleanup==="blocked";
  const progress=d.Retrying?"清理未完成 · 最早重试 "+when(d.Due):"清理中";
  const status=waiting?"最早执行 · "+when(d.Due):running?progress:blocked?"清理已停止":"";
  const control=waiting?"撤销申请":enabled&&d.Candidate&&!running?"申请清理":"";
  return [esc(d.Origin)+"<small>"+when(d.DataTime)+"</small>",size(d.Bytes),
   esc(d.Reason)+(d.Keeper?"<small>保留并复核 "+esc(d.Keeper)+"</small>":"")+"<small>"+esc(status)+"</small><small>"+esc(d.Detail)+"</small>",
   (control?'<button type="button" data-cleanup="'+i+'">'+control+'</button>':blocked?"":"—")+
    (blocked?'<button type="button" data-cleanup="'+i+'" data-cancel="1">撤销已停止的申请</button>':"")];
 }),"尚无副本");
}
async function cleanupList(id){
 const loaded=await loadReplicaRetention(id);
 if(!loaded)return;
 const {view,replica:r,path}=loaded;
 show("安全清理 · "+r.name+" → "+view.Target,'<div id="cleanupList">'+cleanupTable(view,r.enabled==="1")+'</div>');
 const list=$("#cleanupList");
 list.onclick=e=>{
  const button=e.target.closest("[data-cleanup]");
  if(!button)return;
  const d=view.Versions[Number(button.dataset.cleanup)],cancel=d.Cleanup==="waiting"||button.dataset.cancel==="1";
  list.innerHTML='<form id="cleanupConfirm"><p>'+esc(r.name)+" → "+esc(view.Target)+" · "+when(d.DataTime)+"</p><code>"+esc(d.Origin)+"</code>"+(!cancel&&d.Keeper?"<p>保留并复核 <code>"+esc(d.Keeper)+"</code></p>":"")+
   (cancel?'<p>撤销后保留这份副本。</p>':'<p class="alert">等待期结束且检查通过后，将永久删除上述副本。主池版本不受影响。</p><label>输入完整版本 ID 确认<input name="Name" autocomplete="off" required></label><label>申请原因（写入审计）<input name="Reason" maxlength="75" required></label>')+
   '<button class="primary">'+(cancel?"确认撤销":"确认申请 · 至少等待 24 小时")+'</button></form>';
  const form=$("#cleanupConfirm"),submit=form.querySelector("button");
  form.onsubmit=async event=>{
   event.preventDefault();
   if(submit.disabled)return;
   submit.disabled=true;
   try{
    const body={Origin:d.Origin,Token:cancel?d.Ticket:view.Token};
    if(!cancel){
     body.Name=form.elements.Name.value.trim();body.Reason=form.elements.Reason.value.trim();
     if(body.Name!==body.Origin||!body.Reason)throw Error("请核对版本 ID 并填写原因");
    }
    await api(path+(cancel?"cancel-cleanup":"cleanup"),"POST",body);
    if(form.isConnected&&dialog.open){dialog.close();await refresh();toast(cancel?"清理申请已撤销":"申请已登记，可在安全清理中撤销")}
   }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
   finally{submit.disabled=false}
  };
 };
}
