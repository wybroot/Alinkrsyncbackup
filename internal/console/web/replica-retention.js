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
function replicaForecast(v){
 const limit=v.Policy.WarnMiB*1048576;
 return `<p>已核验 ${size(v.Used)} · 待首次核验 ${size(v.Pending)}</p>
 ${limit&&v.Used>=limit?'<p class="alert">已达到逻辑容量预警值</p>':""}
 <p class="review">超出保留范围 · ${v.Candidates} 份 · ${size(v.CandidateBytes)}</p>
 <p class="hint">此处只预览，不会删除副本。逻辑大小不含存储开销或失败残留。对象锁日期来自上次核验，实际保护期可能已延长。</p>`+
 table("副本保留明细",["数据时间 / 版本","逻辑大小","上次核验","对象锁截止","判定依据"],v.Versions.map(d=>[
 when(d.DataTime)+"<small>"+esc(d.Origin)+"</small>",size(d.Bytes),when(d.Checked),
 d.LockedThrough?when(d.LockedThrough):v.Mode?"未知":"—",
 (d.Candidate?"候选":"保留")+"<small>"+esc(d.Reason)+"</small>"
 ]),"还没有副本记录");
}
async function replicaRetentionEditor(id){
 const path="replicas/"+id+"/retention",initial=await api(path,"POST",{});
 if(!data)return;
 const p=initial.Policy;
 show("副本保留与预警 · "+initial.Target,`<form id="replicaRetention">
 <label>保留方式<select name="Enabled"><option value="no">保留全部</option><option value="yes" ${p.Enabled?"selected":""}>按规则预览清理候选</option></select></label>
 <div class="rules"><label>最近份数<input type="number" name="Recent" required min="1" max="9999" value="${p.Recent}"></label>
 <label>保留天数<input type="number" name="Days" required min="0" max="3650" value="${p.Days}"></label>
 <label>预警值（MiB）<input type="number" name="WarnMiB" required min="0" max="1099511627776" value="${p.WarnMiB}"></label></div>
 <p class="hint">最近份数和保留天数取并集。预警值设为 0 关闭预警。保存只更新本条复制任务。</p>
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
   const result=await api(path,"POST",{ReplicaPolicy,Token:checked?.Token});
   if(!form.isConnected||!dialog.open)return;
   if(checked){dialog.close();await refresh();toast("已保存副本保留和预警规则");return}
   checked=result;preview.innerHTML=replicaForecast(result);
   button.textContent="确认保存规则 · 不删除副本";
  }catch(err){if(form.isConnected){form.oninput();$("#dialogError").textContent=err.message}}
  finally{button.disabled=false;inputs.forEach(el=>el.disabled=false)}
 };
}
