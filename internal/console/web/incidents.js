"use strict";

let incidentQuery="",incidentCursors=[""];
const incidentStatuses={pending:"待认领",claimed:"处理中",resolved:"已解除",abandoned:"已放弃"};
const incidentActions={"single-read":"单文件读回失败","batch-read":"批量读回发现失败文件",recheck:"提交整版复核",opened:"产生告警",claimed:"认领",note:"处置备注",resolved:"解除告警",abandoned:"放弃复制"};

function incidentDuration(i){
 if(i.status==="abandoned"||i.elapsed==="")return "—";
 const n=Number(i.elapsed);
 return (n>=86400?Math.floor(n/86400)+" 天 ":"")+(n>=3600?Math.floor(n%86400/3600)+" 小时 ":"")+
  (n>=60?Math.floor(n%3600/60)+" 分 ":"")+n%60+" 秒";
}
function incidentBadge(i){
 const cls={pending:"failed",claimed:"running",resolved:"succeeded",abandoned:"abandoned"}[i.status];
 return '<span class="tag '+cls+'">'+incidentStatuses[i.status]+'</span>';
}
function incidentHistoryPage(d){
 if(!d.incidentHistory)return '<p role="status">正在读取告警历史…</p>';
 return table("告警历史",["编号 / 任务","类型","发生时间","状态 / 认领人","解除时间或放弃时间","持续时长","处置"],d.incidentHistory.map(i=>[
  "#"+esc(i.id)+"<small>"+esc(i.name)+"</small>",noticeKind(i.kind),when(i.opened),
  incidentBadge(i)+"<small>"+esc(i.ack||"—")+"</small>",
  i.status==="abandoned"?(i.abandoned?when(i.abandoned):"未记录"):when(i.closed),
  incidentDuration(i),button("incident-detail","详情 · "+esc(i.notes)+" 条备注",i.id)
 ]),"暂无符合条件的告警")+
 '<div class="pager">'+(incidentCursors.length>1?button("incident-prev","上一页"):"")+
 "<span>第 "+incidentCursors.length+" 页</span>"+(d.nextIncident?button("incident-next","下一页"):"")+"</div>"+
 '<p class="hint">时间范围按告警发生日期筛选。持续时长从发现计至解除或本次查询，放弃复制不计恢复耗时。暂停计划也可能解除告警，请核对实际可用版本。</p>';
}

function incidentReadbackHTML(i,r,older){
 if(!r)return "";
 const open=i.status==="pending"||i.status==="claimed";
 let action="";
 if(open&&!older){
  if(r.token)action=button("incident-recheck",r.state==="failed"?"重试整版复核":"安排整版复核",i.id+"/"+r.token,"primary");
  else if(r.enabled==="0")action="复制已暂停，请先恢复复制。";
  else if(r.busy==="1")action="副本有读回、恢复或清理任务，请稍后刷新。";
  else if(r.state==="queued"||r.state==="running")action="整版复核"+esc(labels[r.state])+"。";
  action+=button("incident-reload","刷新状态",i.id);
  if(data?.destinations?.some(d=>d.type==="隔离目录"))action+=button("incident-alternatives","查找同版本副本",r.copy);
 }
 const status=open&&r.state==="succeeded"?"待整版复核":badge(r.state);
 return '<h3>关联副本 #'+esc(r.copy)+'</h3>'+
  table("副本当前状态",["目标 / 源版本","数据时间 / 逻辑大小","状态 / 最近阶段","上次整版通过"],[
   [esc(r.target)+"<small>"+esc(r.origin)+"</small>",when(r.dataTime)+"<small>"+size(r.bytes)+"</small>",
   status+"<small>"+esc(r.phase)+"</small>",when(r.checked)]
  ])+(action?'<div class="pager">'+action+"</div>":"");
}

function incidentHTML(v,older){
 const i=v.Incident;
 const events=v.Events.map(e=>'<li><strong>'+incidentActions[e.action]+'</strong> · '+esc(e.actor)+
  '<small>'+when(e.at)+'</small>'+(e.body?'<p>'+esc(e.body)+'</p>':"")+'</li>').join("");
 const form=i.status==="pending"?button("incident-claim","认领并处理",i.id,"primary"):
  '<form id="incidentNote"><label>追加'+(i.status==="claimed"?"处置":"复盘")+'备注<textarea name="Reason" rows="3" maxlength="1000" required></textarea></label>'+
  '<p class="hint">所有管理员可见，仅支持追加。请勿填写密码、密钥或敏感业务数据。</p><button class="primary">保存备注</button></form>';
 return '<section class="incident">'+incidentBadge(i)+" "+esc(i.name)+" · "+noticeKind(i.kind)+
  '<small>发生于 '+when(i.opened)+' · 持续 '+incidentDuration(i)+'</small>'+
  (i.ack?'<small>认领人 '+esc(i.ack)+" · 认领时间 "+(i.claimed?when(i.claimed):"未记录")+'</small>':"")+
  (i.status==="resolved"?"<small>解除时间 "+when(i.closed)+"</small>":"")+
  (i.status==="abandoned"?"<small>放弃时间 "+(i.abandoned?when(i.abandoned):"未记录")+"</small>":"")+
  incidentReadbackHTML(i,v.Readback,older)+(older?"":form)+'<h3>处置记录 · 最新在前</h3>'+
  (events?'<ol>'+events+'</ol>':'<p class="hint">升级前的告警没有详细处置记录。</p>')+
  '<div class="pager">'+(older?button("incident-detail","回到最新",i.id):"")+
  (v.Next?button("incident-older","更早记录",i.id+"/"+v.Next):"")+'</div></section>';
}

async function openIncident(id,before=""){
 const path="incidents/"+id;
 const prior=dialog.open?$("#detail").firstChild:null;
 const startPage=page;
 if(before&&$("#incidentNote")?.elements.Reason.value.trim()&&!confirm("切换记录将丢弃未保存的备注，继续吗？"))return;
 const v=await api(path+(before?"?before="+encodeURIComponent(before):""));
 if(data?.me.Role!=="admin"||page!==startPage||(dialog.open?$("#detail").firstChild:null)!==prior)return;
 const html=incidentHTML(v,Boolean(before));
 if(dialog.open)$("#detail").innerHTML=html;
 else show("告警 #"+id,html);
 $("#dialogError").textContent="";
 dialog.scrollTop=0;
 const form=$("#incidentNote");
 if(!form)return;
 const submit=form.querySelector("button");
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  const Reason=form.elements.Reason.value.trim();
  if(!Reason){$("#dialogError").textContent="请填写备注";return}
  submit.disabled=true;
  try{
   await api(path+"/notes","POST",{Token:v.Incident.revision,Reason});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("已保存处置备注")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}

async function incidentCommand(op,id){
 if(op==="incident-detail")return openIncident(id);
 if(op==="incident-alternatives"){
  if(!dialog.open||data?.me.Role!=="admin")return;
  if($("#incidentNote")?.elements.Reason?.value?.trim()&&!confirm("切换将丢弃未保存的备注，继续吗？"))return;
  const prior=$("#detail").firstChild,startPage=page,csrf=data.me.CSRF;
  const list=await api("archive-points/"+encodeURIComponent(id)+"/alternatives");
  if(!dialog.open||prior!==$("#detail").firstChild||page!==startPage||data?.me.CSRF!==csrf)return;
  stopArchiveView();
  archiveView={csrf,incidentPage:page,seq:0,q:"",alternatives:{list,paths:[]}};
  $("#detail").innerHTML=alternativeHTML(archiveView.alternatives);
  $("#dialogError").textContent="";
  dialog.scrollTop=0;
  return;
 }
 if(op==="incident-recheck"||op==="incident-reload"){
  if(!dialog.open||data?.me.Role!=="admin")return;
  const [number,Token]=id.split("/");
  if($("#incidentNote")?.elements.Reason?.value?.trim()&&!confirm("刷新将丢弃未保存的备注，继续吗？"))return;
  if(op==="incident-recheck"){
   if(!Token||!confirm("确认从本条告警安排整版复核？系统将读取该副本的全部数据。"))return;
   const prior=$("#detail").firstChild;
   await api("incidents/"+encodeURIComponent(number)+"/recheck","POST",{Token});
   if(!dialog.open||prior!==$("#detail").firstChild)return;
   toast("整版复核已入队");
  }
  return openIncident(number);
 }
 if(op==="incident-older")return openIncident(...id.split("/"));
 if(op==="incident-claim"){
  await api("notices/"+id+"/ack","POST",{});
  if(dialog.open)await openIncident(id);
  await refresh();return;
 }
 if(op==="clearFilters"){incidentQuery="";incidentCursors=[""];$("#filters").replaceChildren();versionFilters()}
 if(op==="incident-prev"&&incidentCursors.length>1)incidentCursors.pop();
 if(op==="incident-next"&&data.nextIncident)incidentCursors.push(data.nextIncident);
 await refreshHistory();
}
