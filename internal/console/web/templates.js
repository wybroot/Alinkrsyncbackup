"use strict";

const batchLabels={create:"创建任务",pause:"暂停计划",resume:"恢复计划"};

function templateSummary(p){
 const retention=p.Policy.Enabled?Object.entries(retainFields).map(([key,label])=>label+" "+esc(p.Policy[key])).join(" · "):"保留全部版本";
 const copies=p.Target?`副本 → ${esc(p.Target)} · ${esc(p.CopyCron||"发布后复制")} · ${p.Recheck?"每 30 天复核":"手动复核"}<small>池标识 ${esc(p.Pool)}</small>`:"仅主池";
 const routes=p.Routes==null?"跟随系统":p.Routes.length?esc(p.Routes.join("、")):"仅站内";
 return `${p.Enabled?"按计划执行":"计划停用"} · ${esc(p.Cron)} · ${esc(p.Zone)}<small>${retention}</small>${copies}<small>通知 · ${routes}</small>`;
}
function templatesPage(){
 return `<article class="panel"><div class="template-actions">${button("template-new","＋ 新建模板","","primary")}
 ${button("template-pause","批量暂停计划")}${button("template-resume","批量恢复计划")}</div>
 <p class="hint">创建任务时复制模板规则。修改或删除模板不会影响已有任务。批量操作可先预览，每批最多 50 项。</p></article>`+
 table("策略模板",["模板","计划与保护规则","最近更新","操作"],data.templates.map(t=>[
 esc(t.name),templateSummary(JSON.parse(t.body)),esc(t.actor)+"<small>"+when(t.updated)+"</small>",
 button("template-create","批量创建",t.id,"primary")+button("template-edit","编辑",t.id)+button("template-delete","删除",t.id)
 ]),"尚无模板。新建一个模板，即可为多台来源主机创建任务。");
}
function templateRules(fields,targets){
 const {Cron,Zone,Enabled,Policy,Target,Token,Setup,Recheck}=wizardPayload(fields,true,targets);
 return {Cron,Zone,Enabled,Policy,Target,Pool:Token,CopyCron:Setup.CopyCron,Recheck,Routes:Setup.Routes};
}
function templateCommand(op,id){
 const t=data.templates.find(t=>t.id===id);
 if(id&&!t)throw Error("模板已删除，请刷新后重试");
 if(batchLabels[op])return batchDialog(op,t);
 const remove=op==="delete",p=t?JSON.parse(t.body):null;
 const targets=(data.targets||[]).filter(t=>t.selectable==="true"),channels=data.channels||{};
 const steps=wizardSteps([],true,targets,channels,p?.Routes).slice(1,-1);
 const editor=steps.map(([title,html])=>"<h3>"+title+"</h3>"+html).join("");
 show(remove?"删除模板":t?"编辑模板":"新建模板",`<form id="templateForm">
 ${remove?"<p>已有任务不受影响。请输入完整模板名 <b>"+esc(t.name)+"</b> 确认删除。</p>":""}
 <label>模板名称<input name="Name" required maxlength="40" value="${esc(remove?"":t?.name||"")}"></label>
 ${remove?"":editor}<button class="primary">${remove?"确认删除":"保存模板"}</button></form>`);
 const form=$("#templateForm"),els=form.elements,submit=form.querySelector("button");
 if(!remove){
  if(p){
   for(const key in retainFields)els[key].value=p.Policy[key];
   for(const key of ["Cron","Zone","CopyCron","Target"])els[key].value=p[key];
   for(const [key,state] of Object.entries({Enabled:p.Enabled,Recheck:p.Recheck,Cleanup:p.Policy.Enabled}))els[key].value=state?"yes":"no";
   els.Preset.value=p.Cron;
   if(!els.Preset.value)els.Preset.value="";
   if(p.Target&&!targets.some(t=>t.id===p.Target&&t.pool===p.Pool)){
    els.Target.add(new Option("原副本池不可用或已更换，请重新选择 · "+p.Target,"",true,true),0);
    els.Target.options[0].disabled=true;
   }
   if(p.Routes?.some(id=>!Object.hasOwn(channels,id))){
    els.RouteMode.add(new Option("原渠道已移除，请重新选择通知方式","",true,true),0);
    els.RouteMode.required=true;
    els.RouteMode.options[0].disabled=true;
   }
  }
  els.Preset.onchange=()=>{if(els.Preset.value)els.Cron.value=els.Preset.value};
  els.Cron.oninput=()=>{els.Preset.value=""};
  els.Target.onchange=()=>{$("#copyOptions").hidden=!els.Target.value};
  els.Target.onchange();
  bindRouteFields(form);
 }
 form.onsubmit=async e=>{
  e.preventDefault();submit.disabled=true;
  try{
   if(!remove&&els.Target.selectedOptions[0]?.disabled)throw Error("请重新选择副本目标或仅备份到主池");
   const fields=new FormData(form),body={ID:t?.id,Revision:t?.revision,Name:fields.get("Name").trim()};
   if(!remove)body.Rules=templateRules(fields,targets);
   await api("templates/"+(remove?"delete":"save"),"POST",body);
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast(remove?"模板已删除":"模板已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}
function batchCandidates(mode){
 if(mode==="create")return data.hosts||[];
 return data.jobs.filter(j=>j.archived!=="1"&&(j.due==="0")===(mode==="resume"));
}
function batchReview(v){
 return `<p>${esc(v.Name)} · 共 ${v.Rows.length} 项 · 请在 ${when(v.Expires)} 前确认</p>`+
 (v.Rules?templateSummary(v.Rules):"")+
 table("本次变更",["任务","来源标识","计划","下次执行"],v.Rows.map(r=>[
 esc(r.Name),esc(r.Host),esc(r.Cron)+"<small>"+esc(r.Zone)+"</small>",esc(r.Next||"停用")
 ]));
}
function batchDialog(mode,t){
 const choices=batchCandidates(mode),create=mode==="create",label=batchLabels[mode];
 if(!choices.length)throw Error(create?"请先登记来源主机":"没有可"+label+"的任务");
 const rows=choices.map((c,i)=>`<div class="batch-item"><label><input type="checkbox" name="Item" value="${i}">${esc(c.name)} · ${esc(c.id)}</label>
 ${create?`<input name="Name${i}" aria-label="${esc(c.name)} 的任务名称" maxlength="40" value="${esc(t.name+" · "+c.name)}">`:`<small>${esc(c.host)} · ${esc(c.cron)} · ${esc(c.zone)}</small>`}</div>`);
 show("批量"+label+(t?" · "+t.name:""),`<form id="batchForm"><div id="batchChoices">
 <p>${create?"勾选来源并核对任务名称，每个来源创建一个任务。":"勾选要调整的任务。仅调整主备份计划，运行中的任务不受影响。"}每批 1 至 50 项。</p>
 ${rows.join("")}</div><div id="batchReview" hidden></div>
 <button type="button" id="batchBack" hidden>返回修改</button><button class="primary">预览变更</button></form>`);
 const form=$("#batchForm"),back=$("#batchBack"),submit=form.querySelector(".primary"),review=$("#batchReview"),list=$("#batchChoices");
 let ticket="";
 back.onclick=()=>{ticket="";list.hidden=false;review.hidden=back.hidden=true;submit.textContent="预览变更";$("#dialogError").textContent=""};
 form.onsubmit=async e=>{
  e.preventDefault();submit.disabled=back.disabled=true;$("#dialogError").textContent="";
  try{
   if(!ticket){
    const fields=new FormData(form);
    const Items=fields.getAll("Item").map(i=>({ID:choices[i].id,Name:create?fields.get("Name"+i).trim():undefined}));
    if(!Items.length||Items.length>50)throw Error("每批请选择 1 至 50 项");
    if(create&&Items.some(item=>!item.Name))throw Error("请填写所选来源的任务名称");
    const v=await api("templates/preview","POST",{Mode:mode,ID:t?.id,Revision:t?.revision,Items});
    if(!form.isConnected||!dialog.open)return;
    review.innerHTML=batchReview(v);ticket=v.Ticket;
    list.hidden=true;review.hidden=back.hidden=false;submit.textContent="确认"+label+" · "+v.Rows.length+" 项";
    dialog.scrollTop=0;
    return;
   }
   const result=await api("templates/apply","POST",{Ticket:ticket});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast(label+"成功 · "+result.ids.length+" 项")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=back.disabled=false}
 };
}
