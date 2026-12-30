"use strict";

const planActions={
 pause:["暂停计划","暂停定时触发并解除时效告警。已入队的任务、自动重试和清理继续运行，仍可手动备份。"],
 resume:["恢复计划","从当前时间之后的下一个计划点开始执行。跳过暂停期间的计划。"],
 clone:["克隆任务","复制来源、执行周期、时区、保留规则和通知选择。新计划与自动清理保持停用，备份时效恢复默认值，需单独配置编排、副本和演练。"],
 archive:["归档任务","停止新备份并撤销主池自动清理候选。历史版本仍可恢复，已有复制、校验和演练独立运行。"],
 unarchive:["解除归档","恢复手动备份和编辑功能。定时计划及自动清理仍然停用。"],
 delete:["删除空任务","永久移除此空任务的配置，保留变更记录和审计。"]
};

function planButtons(job,admin){
 const archived=job.archived==="1";
 const edit=archived?"":button("run","立即备份",job.id)+button("job","编辑计划",job.id)+button("retention","保留策略",job.id);
 const extra=(admin&&!archived?button("plan-options","采集设置",job.id)+button("flow","任务编排",job.id)+button("freshness","备份时效",job.id):"")+(admin?button("replicate","创建副本",job.id)+button("job-notifications","任务通知",job.id):"");
 return edit+extra+(admin||!archived?button("lifecycle","任务管理",job.id):"");
}

function planSummary(p){
 const rules=Object.entries(retainFields).map(([key,label])=>label+" "+p.Policy[key]).join(" · ");
 const routes=p.Routes==null?"跟随系统":p.Routes.length?p.Routes.join("、"):"仅站内";
 return esc(p.Name)+" · "+esc(p.Host)+"<small>"+(p.Archived?"已归档":p.Enabled?"已启用":"已停用")+" · "+esc(p.Cron)+" · "+esc(p.Zone)+"</small>"+
  "<small>自动清理"+(p.Policy.Enabled?"开启":"关闭")+" · 保留时区 "+esc(p.Policy.Zone||p.Zone)+" · "+esc(rules)+"</small><small>通知 · "+esc(routes)+"</small>"+planInfo(p.Options)+freshnessSummary(p.Freshness)+(p.Flow?flowInfo(p.Flow.Before,p.Flow.Start,p.Flow.End,p.Flow.Retries):"");
}

function managementHTML(view,admin){
 const p=view.Config,choices=[];
 if(!p.Archived)choices.push(p.Enabled?"pause":"resume");
 if(admin){
  choices.push("clone");
  if(p.Archived)choices.push("unarchive");
  else if(!view.Busy)choices.push("archive");
  if(view.CanDelete)choices.push("delete");
 }
 const help=!admin?"":view.Busy?"备份、重试或清理尚未结束，暂不能归档。":p.Archived&&!view.CanDelete?"有历史或关联记录，无法删除。":"";
 const history=admin?table("配置变更 · 最近 30 条",["时间 / 操作人","操作和配置"],(view.History||[]).map(row=>[
  when(row.at)+"<small>"+esc(row.actor)+"</small>",
  "<details><summary>"+esc(row.action)+"</summary>"+planSummary(JSON.parse(row.body))+"</details>"
 ]),"暂未记录配置变更"):"";
 return '<p>'+esc(p.Host)+" · "+esc(p.Cron)+" · 计划时区 "+esc(p.Zone)+" · 保留时区 "+esc(p.Policy.Zone||p.Zone)+'</p>'+
 (help?'<p class="hint">'+help+'</p>':"")+
 (choices.length?'<form id="managePlan"><label>操作<select name="Operation"><option value="">请选择操作</option>'+
 choices.map(op=>'<option value="'+op+'">'+planActions[op][0]+'</option>').join("")+
 '</select></label><p id="planEffect" role="status"></p><label id="planInput" hidden><span></span><input name="Name" autocomplete="off"></label>'+
 '<button type="submit" class="primary" disabled>确认操作</button></form>':"")+history;
}

async function managePlan(id){
 const path="jobs/"+id+"/lifecycle",view=await api(path);
 if(!data)return;
 const p=view.Config;
 show("任务管理 · "+p.Name,managementHTML(view,data.me.Role==="admin"));
 const form=$("#managePlan");
 if(!form)return;
 const button=form.querySelector("button"),operation=form.elements.Operation,name=form.elements.Name;
 operation.onchange=()=>{
  const op=operation.value,clone=op==="clone",typed=clone||op==="archive"||op==="delete";
  $("#dialogError").textContent="";
  $("#planEffect").textContent=op?planActions[op][1]:"";
  $("#planInput").hidden=!typed;
  $("#planInput span").textContent=clone?"新任务名称":"输入任务名称确认 · "+p.Name;
  name.value="";name.required=typed;
  button.disabled=!op;
  button.textContent=op?"确认"+planActions[op][0]:"确认操作";
 };
 form.onsubmit=async e=>{
  e.preventDefault();
  if(button.disabled)return;
  const op=operation.value;
  if((op==="archive"||op==="delete")&&name.value!==p.Name){$("#dialogError").textContent="任务名称不一致";return}
  operation.disabled=button.disabled=true;
  try{
   await api(path+"/"+op,"POST",{Name:name.value,Token:view.Token});
   if(!form.isConnected||!dialog.open)return;
   dialog.close();page="jobs";focusList="";await refresh();toast(planActions[op][0]+"成功");
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{operation.disabled=button.disabled=false}
 };
}

function matchesJobFilter(job,filter){
 if(filter?.startsWith("one:"))return job.id===filter.slice(4);
 if(filter==="freshness")return job.archived!=="1"&&job.due!=="0"&&Boolean(job.missed||job.stale);
 if(filter==="archived")return job.archived==="1";
 if(filter==="unprotected")return job.archived!=="1"&&!job.latest;
 if(filter==="scheduled")return job.archived!=="1"&&job.due!=="0";
 if(filter==="disabled")return job.archived!=="1"&&job.due==="0";
 return true;
}

function jobFilters(jobs,current){
 const options=[["","全部"],["scheduled","已启用"],["disabled","已停用"],["archived","已归档"],["unprotected","暂无可用版本"],["freshness","时效异常"]];
 return '<div class="job-filters" role="group" aria-label="按任务状态筛选">'+options.map(([id,label])=>{
  const count=jobs.filter(job=>matchesJobFilter(job,id)).length;
  return '<button data-do="job-filter" data-id="'+id+'" aria-pressed="'+(current===id)+'">'+label+' · '+count+'</button>';
 }).join("")+'</div>';
}
