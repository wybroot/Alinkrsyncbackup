"use strict";

function freshnessBadge(j){
 if(j.archived==="1"||j.due==="0")return "";
 const deadline=j.latest?"数据时效截止":"首次备份截止";
 return (j.dataDeadline?"<small>"+deadline+" "+when(j.dataDeadline)+"</small>":"")+
  (j.startDeadline?"<small>启动截止 "+when(j.startDeadline)+"</small>":"")+
  [j.stale,j.missed].filter(Boolean).map(msg=>'<small class="bad">'+esc(msg)+'</small>').join("");
}

function freshnessSummary(f){
 if(!f)return "";
 return "<small>数据时限 "+(f.MaxHours?esc(f.MaxHours)+" 小时":"自动")+" · 宽限 "+esc(f.GraceMinutes)+" 分钟</small>";
}

function freshnessForm(p){
 const f=p.Freshness;
 return `<form id="freshnessForm">
 <p>${esc(p.Cron)} · ${esc(p.Zone)} · ${p.Enabled?"正在监控":"启用计划后开始监控"}</p>
 <label>数据时限（小时）<input name="MaxHours" type="number" min="0" max="8760" required value="${esc(f.MaxHours)}"></label>
 <p class="hint">填 0 自动计算。系统比较数据时间后 26 小时和下一计划点加宽限，采用较晚的时间。填 1 至 8760 时，从数据时间起固定计时。</p>
 <label>宽限时间（分钟）<input name="GraceMinutes" type="number" min="1" max="10080" required value="${esc(f.GraceMinutes)}"></label>
 <p class="hint">超过宽限仍未启动，或首次计划超过宽限仍无可用版本，系统将告警并冻结清理。等待前置任务或启动窗口也会计时。保存后立即复查。</p>
 <button class="primary">保存备份时效</button></form>`;
}

async function freshnessEditor(id){
 const path="jobs/"+id,view=await api(path+"/lifecycle");
 if(!data)return;
 if(view.Config.Archived)throw Error("请先解除归档");
 show("备份时效 · "+view.Config.Name,freshnessForm(view.Config));
 const form=$("#freshnessForm"),submit=form.querySelector("button");
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  const {MaxHours,GraceMinutes}=form.elements;
  const Freshness={MaxHours:Number(MaxHours.value),GraceMinutes:Number(GraceMinutes.value)};
  submit.disabled=true;
  try{
   await api(path+"/freshness","PUT",{Token:view.Token,Freshness});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("备份时效已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}
