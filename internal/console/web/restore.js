"use strict";
function deliveryTable(){
 const records=data.deliveries||[];
 const history=table("我的恢复记录",["创建时间 / 恢复 ID","目标 / 源版本","状态","进度或结果","操作"],records.map(r=>{
  // Interrupted work may still carry a report from the previous operation.
  const report=r.state==="interrupted"?{}:JSON.parse(r.result||"{}");
  const rollback=r.canRollback==="true";
  const counts=rollbackCounts(report,r.operation)||deliveryCounts(r,report);
  return [when(r.created)+"<small>"+esc(r.id)+"</small>",esc(r.target)+"<small>"+esc(r.origin)+"</small>",badge(r.state),
   r.phase?progress(r)+(counts?"<small>"+counts+"</small>":""):counts||"—",
   button("details","详情",r.id)+(rollback?button("rollback","回退覆盖",r.id):"")];
 }));
 return '<section id="deliveryHistory">'+history+'<div class="pager">'+(deliveryCursors.length>1?button("prevDeliveries","上一页"):"")+
  " 第 "+deliveryCursors.length+" 页 · 本页 "+records.length+" 条 "+(data.nextDelivery?button("nextDeliveries","下一页"):"")+"</div></section>";
}
function deliveryCounts(r,report){
 if(r.operation==="download")return "文件下载";
 if(report.Written==null||r.operation==="rollback"||r.state==="interrupted")return "";
 if(r.state==="failed"&&!report.Written&&!report.Skipped)return "";
 const items=r.operation==="preview"?"计划 "+report.Items:"已写 "+report.Written;
 return esc(items+" 项 · 重名 "+report.Conflicts+" 项"+(report.Skipped?" · 跳过或属性差异 "+report.Skipped+" 项":""));
}
function rollbackCounts(r,operation){
 if(operation!=="rollback"||!r.Rollback||r.Unchanged==null)return "";
 return esc("本次回退 "+r.Written+" 项 · 已是原状 "+r.Unchanged+" 项");
}
function reportHTML(r,operation){
 const counts=rollbackCounts(r,operation);
 let summary="";
 if(operation==="download")summary="<p>文件下载</p>";
 else if(counts)summary="<p>计划覆盖 "+esc(r.Items)+" 项 · "+counts+"</p>";
 else if(r.State!=="failed"||r.Items||r.Written){
  const writes=operation==="preview"||r.State==="preview"?"":" · 已写 "+esc(r.Written)+" 项";
  summary=`<p>共 ${esc(r.Items)} 项 · ${size(r.Bytes)} · 可用 ${size(r.Free)}</p>
   <p>重名 ${esc(r.Conflicts)} 项${writes} · 跳过或属性差异 ${esc(r.Skipped)} 项</p>
   ${r.Replacements==null?"":"<p>计划覆盖 "+esc(r.Replacements)+" 个普通文件</p>"}`;
 }
 return `${summary}
 ${r.Rollback?"<small>回退记录 "+esc(r.Rollback)+"</small>":""}
 ${(r.Details||[]).length>=100?"<p class=hint>最多显示 100 条提示，请同时核对重名、跳过或属性差异的总数。</p>":""}
 <div class="scroll restore-notes">${(r.Details||[]).map(x=>"<p>"+esc(x)+"</p>").join("")}</div>
 ${r.Error?'<p class="alert restore-notes">'+esc(r.Error)+"</p>":""}`;
}
const changes={added:"新增",deleted:"已删除",content:"内容变化",metadata:"属性变化",type:"类型变化"};
function changeOptions(counts){
 const total=Object.keys(changes).reduce((sum,key)=>sum+counts[key],0);
 return '<option value="">全部变化 · '+total+' 项</option>'+Object.entries(changes).map(([key,title])=>
  '<option value="'+key+'">'+title+' · '+esc(counts[key])+' 项</option>').join("");
}
function attributeChanges(before,after){
 if(!before||!after)return "";
 const fields=[["Permissions","权限"],["UID","属主 UID"],["GID","属组 GID"],["ModifiedUTC","修改时间（UTC）"]];
 return fields.filter(([key])=>before[key]!==after[key]).map(([key,title])=>
  "<small>"+title+" "+esc(before[key])+" → "+esc(after[key])+"</small>").join("");
}
// HTML collapses whitespace and normalizes CR to LF. Quote ambiguous
// names for display only, keeping literal quotes and backslashes distinct.
function pathLabel(path){
 if(!path||!/(^|\/) | ( |\/|$)|["\\\x00-\x1f\x7f-\x9f\u200b-\u200f\u202a-\u202e\u2060\u2066-\u2069]|[^\S ]/.test(path))return path;
 return JSON.stringify(path).replace(/[\s\x7f-\x9f\u200b-\u200f\u202a-\u202e\u2060\u2066-\u2069]/g,
  ch=>"\\u"+ch.charCodeAt(0).toString(16).padStart(4,"0"));
}
function pathHTML(path){
 return esc(pathLabel(path));
}
function matchedPath(item){
 if(!item.MatchedPath)return "";
 return "<small>内容相同，可能改名或移动 · "+(item.Change==="deleted"?"当前路径 ":"基准路径 ")+pathHTML(item.MatchedPath)+"</small>";
}
function fileRows(items,chosen,flat){
 return items.map((item,i)=>{
  const removed=item.Change==="deleted",dir=item.Kind==="dir",link=item.Kind==="link";
  const path=pathHTML(flat?item.Path:item.Path.split("/").pop());
  const title=dir&&!removed?`<button type="button" class="file-open" data-open="${i}">${path}</button>`:`<span>${path}</span>`;
  const checkbox=removed||link?"":`<input type="checkbox" aria-label="选择 ${pathHTML(item.Path)}" data-pick="${i}" ${chosen.has(item.Path)?"checked":""}>`;
  const meta=[changes[item.Change],dir?"目录":link?"链接 · 在线恢复跳过":size(item.Bytes),new Date(item.Modified).toLocaleString("zh-CN")];
  return `<div class="file-row"><div>${checkbox}</div><div>${title}<small>${esc(meta.filter(Boolean).join(" · "))}</small>${attributeChanges(item.Previous,item.Attributes)}${matchedPath(item)}</div>
  ${removed&&!link?'<button type="button" data-previous="'+i+'">查看基准版本</button>':!removed&&!dir&&!link?'<button type="button" data-download="'+i+'">下载</button>':""}</div>`;
 }).join("")||'<p class="hint">没有符合条件的条目</p>';
}
function restoreSelection(chosen,whole){
 if(whole)return {};
 if(!chosen.size)throw Error("请勾选文件或目录，或明确选择整个版本");
 if(chosen.size>100)throw Error("一次最多选择 100 个路径");
 return {Paths:[...chosen]};
}
function selectionSummary(paths){
 return paths?'<ol class="selected-paths">'+paths.map(p=>"<li>"+pathHTML(p)+"</li>").join("")+"</ol>":"<strong>整个版本</strong>";
}
function sameRestoreDestination(a,b){
 return a&&b&&["id","type","original","replace","owners"].every(key=>a[key]===b[key]);
}

async function verifyDownloadedFile(blob,expected){
 let hash;
 try{
  hash=await crypto.subtle.digest("SHA-256",await blob.arrayBuffer());
 }catch{
  throw Error("浏览器无法完成 SHA-256 校验，未保存文件。大文件请改用隔离恢复。");
 }
 const actual=Array.from(new Uint8Array(hash),b=>b.toString(16).padStart(2,"0")).join("");
 if(actual!==expected)throw Error("下载不完整或内容与清单中的 SHA-256 不符，未保存文件。请重新下载或校验版本。");
}

function restoreEditor(id,initial=null){
 const version=initial?.version||data.versions.find(v=>v.id===id);
 const job=data.jobs.find(j=>j.id===version.job);
 const choices=(data.destinations||[]).filter(t=>!t.original||t.original===job?.host).sort((a,b)=>Number(b.type==="隔离目录")-Number(a.type==="隔离目录"));
 show("浏览与恢复 · "+version.name,`<form id="restoreForm">
  <p class="review">${when(version.dataTime)} · ${size(version.bytes)}<small>当前版本 ${esc(version.id)}</small></p>
  <div class="file-tools"><input id="fileSearch" type="search" aria-label="搜索相对路径" placeholder="在整个版本搜索路径" autocomplete="off">
   <button type="button" id="findEntry">搜索</button><button type="button" id="fileHome">根目录</button></div>
  <label>比较基准 · 从基准到当前版本<select id="fileBase"><option value="">浏览当前版本</option></select></label>
  <button id="moreBases" type="button" hidden>加载更早版本</button>
  <label hidden id="changeGroup">变化类型 · 数量按搜索路径统计<select id="fileChange"></select></label>
  <div id="fileLocation"></div><div id="fileResults"></div>
  <div id="filePager" class="pager"></div>
  <p class="hint" id="fileStatus" role="status"></p>
  ${choices.length?`<label>恢复范围<select id="fileScope"><option value="selected">勾选的文件和目录</option><option value="all">整个版本</option></select></label>
  <div id="chosenPaths"></div>
  <label>恢复目标<select name="Target">${choices.map(t=>'<option value="'+esc(t.id)+'">'+esc(t.type)+' · '+esc(t.id)+'</option>').join("")}</select></label>
  <label>重名处理<select name="Policy"><option value="skip">跳过</option><option value="rename">另存为新文件</option><option value="replace">覆盖并保留原文件</option></select></label>
  <button type="submit" class="primary">预览恢复</button>`:"<p class=hint>暂无可写目标，可下载普通文件。</p>"}
 </form>`);
 const form=$("#restoreForm"),search=$("#fileSearch"),base=$("#fileBase"),scope=$("#fileScope");
 const filter=$("#fileChange"),results=$("#fileResults"),status=$("#fileStatus"),pager=$("#filePager"),location=$("#fileLocation");
 const chosen=new Set(),bases=new Map(),more=$("#moreBases");
 function fillBases(result,append=false){
  if(!append){bases.clear();base.innerHTML='<option value="">浏览当前版本</option>'}
  for(const v of result.Versions){
   if(bases.has(v.id))continue;
   bases.set(v.id,v);
   base.add(new Option(when(v.time)+" · "+v.id,v.id));
  }
  more.hidden=!result.NextBase;
  more.dataset.cursor=result.NextBase;
 }
 more.onclick=()=>run(async()=>{
  const result=await api("restores/bases","POST",{Version:id,BeforeVersion:more.dataset.cursor});
  if(!form.isConnected||!dialog.open)return;
  if(!result.Versions.length)throw Error("可用版本已变化，请返回根目录刷新");
  fillBases(result,true);
 },"正在读取更早版本…");
 let busy=false,items=[],query={Dir:"",Path:"",Compare:"",Offset:0};
 const run=async(fn,message)=>{
  if(busy)return;
  busy=true;form.inert=true;status.textContent=message;$("#dialogError").textContent="";
  try{await fn()}catch(e){if(form.isConnected&&dialog.open)$("#dialogError").textContent=e.message}
  finally{busy=false;form.inert=false;status.textContent=""}
 };
 function displayChosen(){
  if(!scope)return;
  const all=scope.value==="all";
  results.querySelectorAll("[data-pick]").forEach(box=>{box.disabled=all;box.checked=chosen.has(items[Number(box.dataset.pick)].Path)});
  $("#chosenPaths").innerHTML=all?'<p class="alert">将恢复整个版本，包括未显示的内容。</p>':
   '<p class="hint">已选 '+chosen.size+' / 100 个路径 · 目录包含所有下级内容，跨页保留选择。</p>'+
   (chosen.size?'<div class="selected-paths">'+[...chosen].map((p,i)=>'<div><button type="button" data-remove="'+i+'">移除</button> '+pathHTML(p)+'</div>').join("")+'</div>':"");
 }
 // Single-line inputs discard CR/LF. Keep the original path only while
 // the generated label is untouched. Never decode user-entered text.
 let originalSearch=null;
 function syncSearch(){
  const raw=query.Path;
  const label=query.Exact||/[\r\n]/.test(raw)?pathLabel(raw):raw;
  originalSearch=label===raw?null:raw;
  search.value=label;
 }
 search.oninput=()=>{originalSearch=null};
 function load(next,prefetched){
  return run(async()=>{
   const result=prefetched||await api("restores/explore","POST",{Version:id,...next});
   if(!form.isConnected||!dialog.open)return;
   query=next;items=result.Items;
   if(result.Versions)fillBases(result);
   base.value=query.Compare;
   $("#changeGroup").hidden=!query.Compare;
   filter.innerHTML=query.Compare?changeOptions(result.Counts):"";
   filter.value=query.Filter||"";
   const flat=Boolean(query.Compare||query.Path);
   const parts=query.Dir?query.Dir.split("/"):[];
   location.innerHTML=flat?'<p class="hint">'+(query.Compare?"仅显示差异。打开基准版本可查看已删除的文件或目录，切换时清空勾选。":query.Exact?"基准版本中的原路径":"搜索结果")+(query.Path?" · "+pathHTML(query.Path):"")+'</p>':
    '<div class="file-crumbs">'+["根目录",...parts].map((p,n)=>'<button type="button" data-level="'+n+'">'+pathHTML(p)+'</button>').join(" / ")+"</div>";
   if(result.Hidden)location.innerHTML+='<p class="alert">清单中有 '+result.Hidden+' 个非 UTF-8 路径无法在网页显示。主池在线恢复不能包含这些路径，请单选可见文件，或联系管理员用命令行隔离恢复。</p>';
   results.innerHTML=fileRows(items,chosen,flat);
   if(!scope)results.querySelectorAll("[data-pick]").forEach(box=>box.remove());
   results.scrollTop=0;
   pager.innerHTML=(query.Offset?'<button type="button" data-offset="'+(query.Offset-100)+'">上一页</button>':"")+
    "<span>第 "+(query.Offset/100+1)+" 页 · "+items.length+" 项</span>"+
    (result.Next?'<button type="button" data-offset="'+result.Next+'">下一页</button>':"");
   displayChosen();
  },"正在核对签名清单…").finally(()=>{base.value=query.Compare;filter.value=query.Filter||"";syncSearch()});
 }
 const browse=Dir=>load({Dir,Path:"",Compare:"",Offset:0});
 const find=()=>{
  const Path=originalSearch!==null&&search.value===pathLabel(originalSearch)?originalSearch:search.value;
  return load({Dir:"",Path,Compare:base.value,Filter:base.value&&base.value===query.Compare?filter.value:"",Offset:0});
 };
 base.onchange=filter.onchange=find;$("#findEntry").onclick=find;$("#fileHome").onclick=()=>browse("");
 search.onkeydown=e=>{if(e.key==="Enter"){e.preventDefault();find()}};
 results.onchange=e=>{
  const index=e.target.dataset.pick;
  if(index===undefined)return;
  const path=items[Number(index)].Path;
  if(!e.target.checked)chosen.delete(path);
  else if(chosen.size<100)chosen.add(path);
  else $("#dialogError").textContent="一次最多选择 100 个路径";
  displayChosen();
 };
 form.onclick=e=>{
  const btn=e.target.closest("button");
  if(!btn||busy)return;
  const d=btn.dataset;
  if(d.open!==undefined)browse(items[Number(d.open)].Path);
  if(d.level!==undefined)browse(query.Dir.split("/").slice(0,Number(d.level)).join("/"));
  if(d.offset!==undefined)load({...query,Offset:Number(d.offset)});
  if(d.remove!==undefined){chosen.delete([...chosen][Number(d.remove)]);displayChosen()}
  if(d.previous!==undefined)run(async()=>{
   const v=bases.get(query.Compare),item=items[Number(d.previous)];
   if(!v||item.Change!=="deleted")throw Error("请重新选择比较基准");
   if(chosen.size&&!confirm("打开基准版本将清空当前勾选的 "+chosen.size+" 个路径，继续吗？"))return;
   const next={Dir:"",Path:item.Path,Compare:"",Offset:0,Exact:true};
   const result=await api("restores/explore","POST",{Version:v.id,...next});
   if(!form.isConnected||!dialog.open)return;
   if(!result.Items.some(x=>x.Path===item.Path&&x.Kind===item.Kind))throw Error("基准版本中未找到原路径，请刷新版本列表");
   const previousTarget=choices.find(t=>t.id===form.elements.Target?.value);
   restoreEditor(v.id,{version:{job:version.job,name:version.name,id:v.id,dataTime:v.time,bytes:v.bytes},next,result,previousTarget});
  },"正在核对基准版本与路径…");
  if(d.download!==undefined)return run(async()=>{
   const {Path,Bytes,SHA256}=items[Number(d.download)],session=data.me.CSRF;
   if(!/^[0-9a-f]{64}$/.test(SHA256))throw Error("缺少清单中的 SHA-256，请刷新版本后重试");
   if(!globalThis.crypto?.subtle)throw Error("浏览器无法校验下载内容，请通过 HTTPS 或本机回环地址访问控制台");
   const b=await api("restores/download","POST",{Version:id,Path});
   if(!data||data.me.CSRF!==session)return;
   // A proxy may omit or recompute Content-Length. The signed manifest
   // provides the expected size after the browser decodes the body.
   if(b.size!==Bytes)throw Error(incompleteDownload);
   status.textContent="正在核对下载文件的 SHA-256…";
   await verifyDownloadedFile(b,SHA256);
   if(!data||data.me.CSRF!==session)return;
   const a=document.createElement("a");a.href=URL.createObjectURL(b);a.download=Path.split("/").pop();a.click();setTimeout(()=>URL.revokeObjectURL(a.href),60000);
  },"正在校验并下载文件…");
 };
 if(initial)load(initial.next,initial.result);else browse("");
 if(!choices.length){form.onsubmit=e=>e.preventDefault();return}
 const target=form.elements.Target,policy=form.elements.Policy;
 if(initial){
  if(choices.some(t=>sameRestoreDestination(t,initial.previousTarget)))target.value=initial.previousTarget.id;
  else{
   const missing=new Option("原目标已变化或不可用，请重新选择","");
   missing.disabled=true;
   target.add(missing,0);
   target.value="";
  }
 }
 scope.onchange=displayChosen;displayChosen();
 target.onchange=()=>{policy.value="skip";policy.options[2].disabled=choices.find(t=>t.id===target.value)?.replace!=="true"};
 target.onchange();
 function checkDestination(dest){
  // The dashboard can refresh while this dialog keeps its original options.
  const current=data?.destinations?.find(t=>t.id===dest.id);
  if(!sameRestoreDestination(current,dest))
   throw Error("恢复目标已变化，请重新打开浏览与恢复");
 }
 form.onsubmit=e=>{
  e.preventDefault();
  run(async()=>{
   const request={Version:id,Target:target.value,Policy:policy.value,...restoreSelection(chosen,scope.value==="all")};
   const dest=choices.find(t=>t.id===request.Target);
   if(!dest)throw Error("请重新选择恢复目标");
   checkDestination(dest);
   const result=await api("restores/preview","POST",request);
   if(!dialog.open||!form.isConnected)return;
   checkDestination(dest);
   const paths=request.Paths;
   const sameScope=paths?scope.value==="selected"&&paths.length===chosen.size&&paths.every(p=>chosen.has(p)):scope.value==="all";
   if(!sameScope||request.Target!==target.value||request.Policy!==policy.value)
    throw Error("恢复范围、目标或重名处理已变化，请重新预览");
   if(deliveryCursors.length>1){deliveryCursors=[""];refreshHistory()}
   confirmDelivery(result.id,dest.id,request.Policy==="replace",false,`<section class="review"><strong>${esc(version.name)} · ${when(version.dataTime)}</strong><small>版本 ${esc(version.id)}</small>
   ${selectionSummary(request.Paths)}
   <p>→ ${esc(dest.type)} · ${esc(dest.id)} · ${({skip:"跳过重名",rename:"重名另存",replace:"覆盖重名"})[request.Policy]}</p></section>
   <p>${dest.owners==="true"?"尝试还原数字属主":"按目标账号写入"} · 有效至 ${when(result.expires)}</p>${reportHTML(result.report)}`);
  },"正在校验源版本并检查目标冲突…");
 };
}
// A lost reply can follow a completed write. Keep each ID until dismissed
// or signed out, independently of the currently visible history page.
const deliveryWarnings=new Map();
function renderDeliveryWarnings(){
 $("#deliveryWarnings").innerHTML=Array.from(deliveryWarnings,([key,w])=>
  '<div class="alert"><strong>未能确认'+(w.op==="rollback"?"回退":"恢复")+'结果 · '+esc(w.target)+'</strong>'+
  '<p>恢复 ID '+esc(w.id)+'。请核对恢复目标和“我的恢复记录”，勿重复提交。</p>'+
  (w.message?'<p>'+esc(w.message)+'</p>':"")+
  button("check-delivery","核对记录",key)+" "+button("dismiss-delivery","关闭提示",key)+"</div>"
 ).join("");
}
async function checkDelivery(key){
 const w=deliveryWarnings.get(key);
 if(!w)return;
 const session=data.me.CSRF;
 const current=()=>deliveryWarnings.get(key)===w&&data?.me.CSRF===session&&!dialog.open;
 let result;
 try{result=await api("dashboard"+(w.before?"?deliveryBefore="+encodeURIComponent(w.before):""))}
 catch{if(current())toast("暂时无法读取恢复记录，请稍后核对");return}
 if(!current()||result.me.CSRF!==session)return;
 const row=result.deliveries?.find(r=>r.id===w.id&&r.target===w.target&&r.operation===w.op);
 if(!row)return toast("未找到匹配的操作，请在备份版本 → 我的恢复记录中按恢复 ID 核对");
 showDeliveryDetails(row);
}
function deliveryIdentity(row){
 return `<section class="review">${badge(row.state)} · ${when(row.created)}
  <small>恢复 ID ${esc(row.id)}</small><small>源版本 ${esc(row.origin)}</small></section>`;
}
function showDeliveryDetails(row){
 const body=row.result&&row.state!=="interrupted"?reportHTML(JSON.parse(row.result),row.operation):row.phase?"<p>"+esc(row.phase)+"</p>":"";
 show("恢复详情 · "+row.target,deliveryIdentity(row)+body);
}
function deliveryDialog(id,rollback){
 const find=()=>data?.deliveries?.find(r=>r.id===id);
 const row=find();
 const changed="恢复记录已变化，请返回我的恢复记录重新核对";
 if(!row||rollback&&row.canRollback!=="true")throw Error(changed);
 if(!rollback)return showDeliveryDetails(row);
 const phase=row.phase?"<p>"+esc(row.phase)+"</p>":"";
 // A dashboard refresh can replace the row while confirmation stays open.
 const original={...row};
 function recheck(){
  const current=find();
  if(!current||["origin","target","operation","policy","state","phase","result","canRollback"].some(k=>current[k]!==original[k]))
   throw Error(changed);
 }
 confirmDelivery(id,row.target,true,true,deliveryIdentity(row)+phase+
  "<p>回退前会核对所有覆盖项，保留新增文件。请先暂停业务写入，执行中发生变化可能导致部分回退。</p>",recheck);
}
function confirmDelivery(id,name,confirmName,rollback,body,recheck){
 show((rollback?"回退覆盖 · ":"确认恢复 · ")+name,`<form id="applyRestore">${body}
  ${confirmName?'<label>输入目标名称 '+esc(name)+' 确认<input name="Confirm" required autocomplete="off"></label>':""}
  <button class="primary">${rollback?"确认回退":"开始恢复"}</button></form>`);
 $("#applyRestore").onsubmit=async e=>{
  e.preventDefault();
  const form=e.target,session=data.me.CSRF;
  const current=()=>data&&data.me.CSRF===session;
  const op=rollback?"rollback":"apply",before=deliveryCursors.at(-1);
  let submitted=false;
  form.querySelector("button").disabled=true;
  try{
   const payload={ID:id,Confirm:form.elements.Confirm?.value||""};
   if(confirmName&&payload.Confirm!==name)throw Error("请输入完整目标名称");
   recheck?.();
   dialog.close();toast("请在恢复记录中查看进度");
   submitted=true;
   const result=await api("restores/"+op,"POST",payload);
   const state=result?.report?.State;
   if(result?.id!==id||(rollback?state!=="reverted":!["succeeded","partial"].includes(state)))
    throw Error("无法核对恢复响应");
   if(current())toast(name+" · "+labels[state]);
  }catch(err){
   if(!current())return;
   if(submitted&&(!err.status||err.status===408||err.status>=500)){
    deliveryWarnings.set(op+":"+id,{op,id,target:name,before,message:err.status===500?err.message:""});
    renderDeliveryWarnings();
    toast(name+" · 结果未确认，请在页面顶部核对记录，勿重复提交");
   }else if(dialog.open&&form.isConnected)$("#dialogError").textContent=err.message;
   else toast(name+" · "+err.message);
  }finally{form.querySelector("button").disabled=false;if(current())await refresh()}
 };
}
