"use strict";

function flowName(id){
 return data.jobs.find(j=>j.id===id)?.name||"不可用的前置任务";
}
function flowInfo(before,start,end,retries){
 const items=[];
 if(before)items.push("前置 · "+esc(flowName(before)));
 if(start)items.push("启动窗口 · "+esc(start)+"–"+esc(end));
 if(Number(retries)!==2)items.push("超时重试 "+esc(retries)+" 次");
 return items.map(item=>"<small>"+item+"</small>").join("");
}
function flowBadge(f){
 return f?flowInfo(f.before,f.start,f.end,f.retries):"";
}
function flowOrder(id,before){
 const map=new Map((data.flows||[]).map(f=>[f.job,f.before]));
 if(before!==undefined)map.set(id,before);
 const seen=new Set(),names=[];
 while(id){
  if(seen.has(id)||seen.size>=32)throw Error("存在循环依赖或任务链超过 32 项");
  if(!data.jobs.some(j=>j.id===id))throw Error("前置任务不可用或不在权限范围内");
  names.unshift(flowName(id));seen.add(id);id=map.get(id);
 }
 return names.join(" → ");
}
function confirmFlow(id){
 const f=data.flows?.find(f=>f.job===id);
 if(!f?.before&&!f?.start)return true;
 return confirm("确认按以下顺序提交备份？\n"+flowOrder(id)+"\n各任务按自己的启动窗口执行，已有在途备份会合并。");
}
function flowForm(id,p){
 const f=p.Flow;
 const choices=data.jobs.filter(j=>j.id!==id&&j.archived!=="1");
 if(f.Before&&!choices.some(j=>j.id===f.Before))throw Error("前置任务已变化，请刷新后重试");
 return `<form id="flowForm">
 <label>前置备份<select name="Before"><option value="">独立执行</option>
 ${choices.map(j=>`<option value="${esc(j.id)}" ${j.id===f.Before?"selected":""}>${esc(j.name)} · ${esc(j.host)}</option>`).join("")}</select></label>
 <p id="flowOrder" class="review" role="status"></p>
 <p class="hint">每次提交都会触发前置备份，即使它的定时计划已暂停。已在执行或排队的备份会合并。前置备份校验发布后才继续，失败或取消会停止后续步骤。</p>
 <h3>每日启动窗口 · ${esc(p.Zone)}</h3>
 <label>开始时间<input type="time" name="Start" value="${esc(f.Start)}"></label>
 <label>结束时间<input type="time" name="End" value="${esc(f.End)}"></label>
 <p class="hint">两项留空表示全天。支持跨午夜，含开始时间，不含结束时间。手动运行和重试同样受限，窗口结束后已启动的备份继续运行。</p>
 <label>远端估算或传输超时重试<select name="Retries">${[0,1,2].map(n=>`<option value="${n}" ${f.Retries===n?"selected":""}>${n?n+" 次":"不重试"}</option>`).join("")}</select></label>
 <p class="hint">重试约在 1 分钟、5 分钟后进行，权限或校验错误需要人工处理。</p>
 <button class="primary">保存任务编排</button></form>`;
}
async function flowEditor(id){
 const view=await api("jobs/"+id+"/lifecycle");
 if(!data)return;
 if(view.Busy||view.Config.Archived)throw Error("请等待运行结束或解除归档后设置编排");
 show("任务编排 · "+view.Config.Name,flowForm(id,view.Config));
 const form=$("#flowForm"),submit=form.querySelector("button"),before=form.elements.Before;
 before.onchange=()=>{
  try{$("#flowOrder").textContent=flowOrder(id,before.value);submit.disabled=false}
  catch(err){$("#flowOrder").textContent=err.message;submit.disabled=true}
 };
 before.onchange();
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  submit.disabled=true;before.disabled=true;
  try{
   const {Start,End,Retries}=form.elements;
   if((Start.value||End.value)&&(!Start.value||!End.value||Start.value===End.value))throw Error("请填写两个不同的时间，或全部留空");
   const Flow={Before:before.value,Start:Start.value,End:End.value,Retries:Number(Retries.value)};
   await api("jobs/"+id+"/flow","PUT",{Token:view.Token,Flow});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("任务编排已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{before.disabled=submit.disabled=false}
 };
}
