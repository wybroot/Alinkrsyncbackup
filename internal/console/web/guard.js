"use strict";

function guardStatus(v){
 if(v.locked!=="1")return v.expires!=="0"?"计划清理<small>"+when(v.expires)+"</small>":"按策略保留";
 return "已锁定"+(Number(v.holdUntil)>0?"<small>最早可解锁 · "+when(v.holdUntil)+"</small>":"")+
  (v.warning?'<small class="bad">待复核 · '+esc(v.warning)+"</small>":"");
}
function guardButtons(v,admin){
 const lock=v.locked==="1"?"":button("lock",v.expires!=="0"?"撤回并锁定":"锁定",v.id);
 if(!admin)return lock;
 const unlock=v.locked==="1"&&!(Number(v.holdUntil)>Date.now()/1000);
 return lock+button("hold",Number(v.holdUntil)>0?"延长保护":"设置保护期",v.id)+
 (v.warning?button("review","复核异常",v.id):unlock?button("unlock","解锁",v.id):"");
}
function guardDialog(op,id){
 const v=data.versions.find(item=>item.id===id);
 if(!v)throw Error("版本已变化，请刷新后再试");
 const [label,help]={
  hold:["设置最短保护期","从当前时间开始计算，已有期限只能延长。到期仍保持锁定，需另行解锁。"],
  review:["复核异常","请先核查来源和恢复结果。复核后仍会锁定此版本，最后一个异常复核完成后，其他版本可重新参与清理。"],
  unlock:["解除版本保护","解锁后该版本重新参与保留策略计算，符合清理条件时将进入至少 24 小时的等待期。"]
 }[op];
 show(label,`<form id="guardForm"><p>${esc(v.name)} · ${when(v.dataTime)}</p>${guardStatus(v)}
 <p class="hint">${help}</p>
 ${op==="hold"?'<label>天数（1 至 3650）<input type="number" name="HoldDays" required min="1" max="3650" value="30"></label>':""}
 <p>版本 ID · <code>${esc(id)}</code></p>
 <label>输入完整版本 ID 确认<input autocomplete="off" name="Name" required></label>
 <label>操作原因（写入审计）<input name="Reason" required maxlength="75"></label>
 <button class="primary">确认${label}</button></form>`);
 const form=$("#guardForm"),submit=form.querySelector("button");
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  submit.disabled=true;
  try{
   const fields=new FormData(form);
   const body={Name:fields.get("Name").trim(),Token:v.guardRevision,Reason:fields.get("Reason").trim()};
   if(body.Name!==id||!body.Reason)throw Error("请核对版本 ID 并填写操作原因");
   if(op==="hold")body.HoldDays=Number(fields.get("HoldDays"));
   await api("versions/"+id+"/"+op,"POST",body);
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast(op==="review"?"已复核，版本仍受保护":"保护状态已更新")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}
