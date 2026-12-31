"use strict";

let archiveView=null;
function stopArchiveView(){
 if(archiveView)clearTimeout(archiveView.timer);
 archiveView=null;
}
function unconfirmedArchive(message,actions){
 $("#detail").innerHTML='<section id="archiveRestore"><p class="alert">未能确认'+esc(message)+'。请先核对记录，避免重复提交。</p><div class="pager">'+actions+"</div></section>";
}
function archiveButtons(){
 const available=data.destinations?.some(d=>d.type==="隔离目录");
 return '<div class="pager">'+(available?button("archive-open","从异地副本恢复"):"")+button("archive-records","我的副本恢复记录")+button("archive-check-records","我的批量读回")+"</div>";
}
function readbackWarning(since){
 return since?'<small class="bad">文件读回失败，待整版复核 · '+when(since)+'</small>':"";
}
function archiveDestinationHTML(destinations,dest){
 return '<label>隔离恢复目标<select id="archiveDest">'+
  (dest!==undefined&&!destinations.includes(dest)?'<option value="" selected disabled>原目标不可用，请重新选择</option>':"")+
  destinations.map(d=>'<option value="'+esc(d)+'"'+(d===dest?" selected":"")+'>'+esc(d)+"</option>").join("")+"</select></label>";
}
function selectedArchiveDest(){
 const dest=$("#archiveDest").value;
 if(!dest)throw Error("请重新选择隔离恢复目标");
 return dest;
}
function archiveListHTML(v,q,before,dest){
 const rows=v.Items.map(r=>[
  esc(r.name)+"<small>"+esc(r.pool)+"</small>",when(r.time)+"<small>"+esc(r.origin)+"</small>",
  size(r.bytes),when(r.checked)+readbackWarning(r.warningSince),button("archive-alternatives","同版本副本",r.id)+(r.busy==="1"?"已有恢复任务":button("archive-files","浏览文件",r.id)+button("archive-bases","版本对比",r.id)+button("archive-preview","整版预览",r.id))
 ]);
 return '<section id="archiveRestore"><div class="file-tools"><input type="search" id="archiveFind" aria-label="查找副本" placeholder="任务名、存储池或版本 ID" value="'+esc(q)+'">'+button("archive-search","查找")+"</div>"+
  archiveDestinationHTML(v.Destinations,dest)+
  '<p class="hint">可按路径或整版恢复到新目录。列表取自控制库，执行时重新验证归档和可用空间。</p>'+
  table("已发布副本",["任务 / 副本池","数据时间 / 源版本","逻辑大小","上次读回","操作"],rows,"没有符合条件的副本")+
  '<div class="pager">'+button("archive-history","我的恢复记录")+(before?button("archive-first","回到首页"):"")+(v.Next?button("archive-next","更早副本",v.Next):"")+"</div></section>";
}
function alternativeHTML({list:v,paths,dest,checks={},run}){
 const status=x=>!x?"":x.error?'<small role="alert">'+esc(x.error)+"</small>":
  "<small>"+when(x.At)+" · 签名清单通过 · "+esc(x.Files)+" 个文件 · "+size(x.Bytes)+"</small>";
 const rows=v.Items.map(r=>[
  "#"+esc(r.id)+" · "+esc(r.pool)+status(checks[r.id]),when(r.checked),
  r.warningSince?readbackWarning(r.warningSince):r.busy==="1"?"已有恢复任务":
  button("archive-alt-check","检查清单",r.id)+button("archive-alt-preview",paths.length?"预览所选路径":"整版预览",r.id)+
  (!paths.length?button("archive-alt-files","浏览文件",r.id):"")
 ]);
 return '<section id="archiveRestore"><h3>同版本副本 · '+esc(v.Name)+"</h3>"+
  "<p>原副本 #"+esc(v.Copy)+" · "+esc(v.Pool)+" · "+esc(v.Origin)+"<small>"+when(v.Time)+" · "+size(v.Bytes)+"</small></p>"+
  archiveDestinationHTML(v.Destinations,run?dest||"":dest)+
  (paths.length?selectionSummary(paths):"")+
  '<p class="hint">按上次整版读回时间排序。检查清单只核对版本与签名，文件内容在恢复时读回校验。恢复不会解除原副本告警。</p>'+
  table("其他存储池",["副本 / 存储池","上次整版读回","操作或限制"],rows,"未找到符合条件的同版本副本")+
  '<div class="pager">'+(run?button("archive-report","返回恢复详情",run):paths.length?button("archive-edit","返回原选择"):"")+button("archive-first","返回副本列表")+"</div></section>";
}

function archivePreviewHTML(p){
 return '<section id="archiveRestore"><h3>核对恢复范围</h3>'+
  table("来源副本",["任务 / 存储池","源版本 / 数据时间","整版大小","上次读回"],[[esc(p.Name)+"<small>"+esc(p.Pool)+"</small>",esc(p.Origin)+"<small>"+when(p.Time)+"</small>",size(p.Bytes),when(p.Checked)]])+
  (p.WarningSince?'<p class="alert">此副本存在文件读回失败记录。建议优先选择其他已复核版本。继续隔离恢复时，涉及异常分卷的文件可能无法恢复。</p>'+readbackWarning(p.WarningSince):"")+
  (p.Reference?"<p>原副本 #"+esc(p.Reference)+" · 本次从副本 #"+esc(p.Copy)+" 恢复</p>":"")+
  (p.RetryOf?"<p>重试原任务 archive-"+esc(p.RetryOf)+"，沿用原恢复范围。</p>":"")+
  (p.Batch?"<p>待恢复 "+p.Batch.Pending+" 个文件，本批 "+p.Scope.Files+" 个，成功后预计剩余 "+(p.Batch.Pending-p.Scope.Files)+" 个。</p>":"")+
  (p.Review?"<p>仅恢复所选差异文件到新目录，保留原目录全部内容。</p>":"")+
  archiveScopeHTML(p.Scope)+archiveBudgetHTML(p.Budget)+
  '<p>隔离目标 · '+esc(p.Destination)+"<small>新目录 archive-"+esc(p.ID)+"</small></p>"+
  '<p class="hint">不覆盖已有目录。'+(p.Owners?"按配置尝试还原属主。":"未启用属主还原。")+"请核对目标容量。预览有效至 "+when(p.Expires)+"。</p>"+
  '<div class="pager">'+(p.Review?button("archive-review-show","返回复查报告",p.Review):p.Reference?button("archive-alt-back","返回同版本副本"):p.RetryOf?button("archive-report","返回恢复详情",p.RetryOf):p.fromHistory?button("archive-timeline-back","返回路径历史"):p.Scope?button("archive-edit","修改选择"):button("archive-first","返回副本列表"))+button("archive-apply",p.Scope?"确认按路径恢复":"确认整版恢复","","primary")+"</div></section>";
}
function archiveStopButton(r){
 if(r.state==="queued")return button("archive-cancel","取消排队",r.id);
 return r.state==="running"&&r.canStop==="1"?button("archive-stop","停止恢复",r.id):"";
}

function archiveCounters(p){
 if(!p)return "";
 const time="<p>开始执行 · "+when(p.Started)+"</p>";
 if(!p.Known)return time;
 return time+table("文件恢复进度",["已读 / 所选数据","读回校验通过","已校验 / 普通文件"],[
  [size(p.ReadBytes)+" / "+size(p.TotalBytes),size(p.VerifiedBytes),esc(p.VerifiedFiles)+" / "+esc(p.TotalFiles)]
 ]);
}

function archivePublishedCounts(r,result){
 if(r.state!=="succeeded"&&r.state!=="partial")return "";
 const counts=[];
 if(r.restored!=null)counts.push("已恢复 "+esc(r.restored)+" 项");
 if(result)counts.push("读回通过 "+esc(result.VerifiedFiles)+" 个文件",size(result.VerifiedBytes));
 if(r.warnings!=null)counts.push("提示 "+esc(r.warnings)+" 条");
 return counts.join(" · ");
}

function archiveHistoryHTML(v,before,filter="all"){
 const filters={all:"全部",active:"排队及执行中",failed:"失败或中断",stopped:"停止或取消",partial:"部分完成",differences:"复查待核对",retry:"重试任务"};
 const toolbar=Object.entries(filters).map(([key,label])=>button("archive-filter",label,key,key===filter?"primary":"")).join("");
 const rows=v.Items.map(r=>[
  when(r.created)+"<small>"+esc(r.name)+" · "+esc(r.pool)+"</small><small>"+esc(r.origin)+"</small>",
  esc(r.destination)+"<small>archive-"+esc(r.id)+"</small>",
  badge(r.state)+(r.reviewState?"<small>复查 "+badge(r.reviewState)+"</small>":"")+"<small>"+when(r.ended)+"</small>",progress(r)+"<small>"+archivePublishedCounts(r)+"</small>",
  button("archive-report","恢复详情",r.id)+(r.retryOf?button("archive-report","查看原任务",r.retryOf):"")+archiveStopButton(r)
 ]);
 return '<section id="archiveRestore"><div class="pager">'+toolbar+"</div>"+table("我的副本恢复记录",["提交时间 / 版本","目标 / 目录名","状态 / 结束时间","阶段与结果","操作"],rows,"尚无恢复记录")+
  '<p class="hint">排队和执行中每 3 秒刷新。部分完成时请核对权限、属主、时间及符号链接。中断时请先检查目标目录。</p>'+
  '<div class="pager">'+button("archive-history","最新记录")+(before?button("archive-history","刷新本页",before):"")+(v.Next?button("archive-history","更早记录",v.Next):"")+"</div></section>";
}

async function archiveRetryPreview(report,copy,dest){
 const r=report.Run;
 if(!report.RetryAvailable||!dest)throw Error("请刷新详情并选择隔离恢复目标");
 const plan=await api("archive-restores/"+encodeURIComponent(r.id)+"/retry-preview","POST",{Copy:copy,Target:dest});
 if(plan.RetryOf!==r.id||plan.Copy!==copy||plan.Origin!==r.origin||plan.Destination!==dest||
    (copy!==r.copy?plan.Reference!==r.copy:Boolean(plan.Reference))||
    JSON.stringify(plan.Scope?.Paths??null)!==JSON.stringify(report.Scope?.Paths??null))
  throw Error("重试范围或来源已变化，请重新核对");
 return plan;
}

function downloadArchiveJSON(report,name){
 const a=document.createElement("a");
 a.download=name+".json";
 a.href=URL.createObjectURL(new Blob([JSON.stringify(report,null,2)],{type:"application/json"}));
 a.click();setTimeout(()=>URL.revokeObjectURL(a.href),60000);
}

async function openCopyAlternatives(id,watch){
 const prior=$("#detail").firstChild,startPage=page,csrf=data.me.CSRF;
 const current=()=>dialog.open&&page===startPage&&data?.me.CSRF===csrf&&
  (watch?runWatch===watch&&!watch.submitting:prior===$("#detail").firstChild);
 let list;
 try{list=await api("archive-points/"+encodeURIComponent(id)+"/alternatives")}
 catch(err){if(current())throw err;return}
 if(!current())return;
 runWatch=null;
 stopArchiveView();
 archiveView={csrf,entryPage:page,seq:0,q:"",alternatives:{list,paths:[]}};
 $("dialog h2").textContent="异地副本恢复与读回";
 $("#detail").innerHTML=alternativeHTML(archiveView.alternatives);
 $("#dialogError").textContent="";
 dialog.scrollTop=0;
}

async function archiveCommand(op,id="",automatic=false){
 if(!["admin","restorer"].includes(data?.me.Role))return;
 if(page!=="versions"&&archiveView?.entryPage!==page)return;
 const opening=op==="archive-open"||op==="archive-records"||op==="archive-check-records";
 if(opening){
  stopArchiveView();
  archiveView={csrf:data.me.CSRF,seq:0,q:""};
  op=op==="archive-open"?"archive-first":op==="archive-check-records"?"archive-check-history":"archive-history";
 }
 const v=archiveView;
 if(!v||v.writing||(!opening&&!dialog.open))return;
 const destSelect=opening?null:$("#archiveDest");
 v.dest=destSelect?.value??v.dest;
 const reviewLimit=opening?null:$("#reviewLimit");
 if(v.reviewPage&&reviewLimit)v.reviewPage.limit=reviewLimit.value;
 const retrySelect=opening?null:$("#archiveRetryDest");
 if(op==="archive-retry"||op==="archive-alt-restore")v.retryDest=retrySelect?.value;
 if(op==="archive-apply"&&(!v.plan||!confirm("确认从 "+v.plan.Pool+(v.plan.Scope?" 恢复选中的 "+v.plan.Scope.Paths.length+" 个路径到 ":" 恢复整个版本到 ")+v.plan.Destination+" 的新目录？")))return;
 if(op==="archive-review-start"){
  if(!v.report?.CanReview||v.report.Run.id!==id)throw Error("请刷新恢复详情后确认复查目录");
  if(!confirm("确认按原范围复查隔离目录？系统会重新读取已恢复文件并核对签名清单。"))return;
 }
 if(op==="archive-review-cancel"&&!confirm("确认取消本次复查？"))return;
 if(op==="archive-stop"&&!confirm("停止本次恢复？系统将放弃尚未发布的文件。重试会按原范围从头恢复。"))return;
 if(op==="archive-cancel"&&!confirm("取消仍在排队的副本恢复？"))return;
 if(op==="archive-check-apply"&&(!v.check||!confirm("确认读回 "+v.check.Items.length+" 个文件并核对 SHA-256？")))return;
 if(op==="archive-check-review"&&!confirm("确认安排整版复核？系统会读取该副本的全部数据。"))return;
 if(op==="archive-check-cancel"&&!confirm("停止本次读回并保留已完成的明细？"))return;
 // Export the visible snapshot without interrupting a pending or scheduled refresh.
 if(op==="archive-dir-export"){
  const {data:report,pages}=v.directories;
  downloadArchiveJSON({...report,Page:pages.length},"restore-directories-"+report.Review+"-"+report.Filter+"-p"+pages.length);
  return;
 }
 if(op==="archive-review-export"){
  const a=document.createElement("a");
  a.href="/api/v1/restore-reviews/"+encodeURIComponent(v.review.Run.id)+"/export";
  a.download="restore-review-"+v.review.Run.id+".json";
  a.click();
  return;
 }
 if(["archive-export","archive-check-export","archive-file-export"].includes(op)){
  const check=op==="archive-check-export",file=op==="archive-file-export";
  const report=file?{...v.fileHistory.data,Page:v.fileHistory.pages.length}:check?v.checked:v.report;
  downloadArchiveJSON(report,file?"restore-file-"+report.Review+"-"+report.Index+"-p"+report.Page:(check?"archive-check-":"archive-restore-")+report.Run.id);
  return;
 }
 clearTimeout(v.timer);
 const seq=++v.seq;
 const current=()=>archiveView===v&&seq===v.seq&&v.csrf===data?.me.CSRF&&(page==="versions"||page===v.entryPage);
 // A select can change without issuing another command. Searches and report
 // refreshes use its latest value, but a preview must keep its original target.
 const target=op==="archive-retry"||op==="archive-alt-restore"?retrySelect:
  ["archive-preview","archive-files","archive-bases","archive-alternatives","archive-alt-files","archive-alt-preview","archive-alt-check"].includes(op)?destSelect:null;
 const requested=target?.value;
 const valid=()=>{
  if(!current()||Boolean(dialog.open)===opening)return false;
  if(target?.value!==requested){
   $("#dialogError").textContent="隔离恢复目标已变化，请重新操作";
   return false;
  }
  return true;
 };
 const schedule=()=>{
  v.timer=setTimeout(()=>{
   if(!current()||!dialog.open)return;
   return archiveCommand(op,id,true).catch(e=>{
    if(v===archiveView&&v.seq===seq+1&&dialog.open)$("#dialogError").textContent=e.message;
   });
  },3000);
 };
 // Only a failed status GET may be repeated. Never replay a submission or preview.
 let statusFailed=false;
 const readStatus=path=>api(path).catch(err=>{statusFailed=true;throw err});
 // A lost response can follow a committed enqueue. Retire the old action
 // and let the operator check the record without submitting it again.
 const submit=async(path,body)=>{
  v.writing=true;
  try{return await api(path,"POST",body)}
  catch(err){
   if(err.status>=400&&err.status<500&&err.status!==408)throw err;
   return null;
  }finally{v.writing=false}
 };
 if(!automatic)$("#dialogError").textContent="";
 let html,watch=false,reportStart=false;
 try{
 if(op==="archive-retry"){
  if(v.report.Run.id!==id)throw Error("请刷新恢复详情");
  const plan=await archiveRetryPreview(v.report,v.report.Run.copy,$("#archiveRetryDest").value);
  if(!valid())return;
  v.plan=plan;html=archivePreviewHTML(plan);
 }else if(op==="archive-alternatives"||op==="archive-alt-selected"||op==="archive-alt-report"||op==="archive-alt-restore"){
  const picked=op==="archive-alt-selected";
  const retry=op==="archive-alt-restore"?v.report:null;
  if(op==="archive-alt-restore"&&(!retry?.RetryAvailable||retry.Run.copy!==id||!["failed","interrupted","stopped"].includes(retry.Run.state)))throw Error("请刷新恢复详情");
  const dest=retry?(retrySelect?.value??retry.Run.destination):picked?v.files.dest:op==="archive-alt-report"?v.checked.Run.destination:$("#archiveDest")?.value;
  const paths=retry?(retry.Scope===null?[]:retry.Scope?.Paths):picked?[...v.files.chosen]:[];
  if(retry&&retry.Scope!==null&&(!Array.isArray(paths)||!paths.length))throw Error("无法核对原选择范围");
  if(picked&&!paths.length)throw Error("请先选择文件或目录");
  const list=await api("archive-points/"+encodeURIComponent(id)+"/alternatives");
  if(!valid())return;
  if(retry&&(list.Copy!==id||list.Origin!==retry.Run.origin))throw Error("原副本版本已变化");
  v.alternatives={list,paths,dest,run:retry?.Run.id,checks:{}};
  html=alternativeHTML(v.alternatives);
 }else if(op==="archive-alt-back"){
  html=alternativeHTML(v.alternatives);
 }else if(op==="archive-alt-preview"||op==="archive-alt-check"){
  const alt=v.alternatives;
  alt.dest=selectedArchiveDest();
  const body={Target:alt.dest,Base:alt.list.Copy,Origin:alt.list.Origin};
  if(op==="archive-alt-check"){
   alt.checks??={};
   delete alt.checks[id];
   $("#dialogError").textContent="正在核对副本 #"+id+" 的签名清单…";
   try{
    const result=await api("archive-points/"+encodeURIComponent(id)+"/alternative-check","POST",body);
    if(!valid())return;
    if(result.Copy!==id||result.Reference!==body.Base||result.Origin!==body.Origin)throw Error("副本版本已变化，请刷新");
    alt.checks[id]=result;
   }catch(e){
    if(!valid())return;
    alt.checks[id]={error:e.message};
   }
   $("#dialogError").textContent="";
   html=alternativeHTML(alt);
  }else if(alt.run){
   if(alt.run!==v.report.Run.id)throw Error("请刷新恢复详情");
   const plan=await archiveRetryPreview(v.report,id,alt.dest);
   if(!valid())return;
   v.plan=plan;html=archivePreviewHTML(plan);
  }else{
   if(alt.paths.length)body.Paths=alt.paths;
   const plan=await api("archive-points/"+encodeURIComponent(id)+"/alternative-preview","POST",body);
   if(!valid())return;
   if(plan.Copy!==id||plan.Reference!==body.Base||plan.Origin!==body.Origin||plan.Destination!==body.Target||
      (alt.paths.length?JSON.stringify(plan.Scope?.Paths)!==JSON.stringify(alt.paths):Boolean(plan.Scope)))
     throw Error("副本、目标或恢复范围已变化，请重新核对");
   v.plan=plan;html=archivePreviewHTML(plan);
  }
 }else if(op==="archive-check-history"){
  const list=await readStatus("archive-checks"+(id?"?before="+encodeURIComponent(id):""));
  if(!valid())return;
  v.checkCursor=id;watch=list.Items.some(active);
  html=checkHistoryHTML(list,id);
 }else if(op==="archive-check-report"){
  const report=await readStatus("archive-checks/"+encodeURIComponent(id));
  if(!valid())return;
  if(v.checked?.Run.id!==id){v.checkFilter="all";v.checkPage=0}
  v.checked=report;watch=active(report.Run)||Boolean(report.Run.warningSince&&["queued","running"].includes(report.Run.copyState));
  html=checkReportHTML(report,v.checkCursor,v.checkFilter,v.checkPage);
 }else if(op==="archive-check-filter"||op==="archive-check-page"){
  if(op==="archive-check-filter"){v.checkFilter=id||"unresolved";v.checkPage=0}
  else v.checkPage=Number(id);
  html=checkReportHTML(v.checked,v.checkCursor,v.checkFilter,v.checkPage);
  if(active(v.checked.Run)||(v.checked.Run.warningSince&&["queued","running"].includes(v.checked.Run.copyState))){watch=true;op="archive-check-report";id=v.checked.Run.id}
 }else if(op==="archive-check-plan-page"){
  html=checkPreviewHTML(v.check,v.retryRun,Number(id));
 }else if(op==="archive-check-preview"||op==="archive-check-retry"){
  const retry=op==="archive-check-retry",run=retry?v.checked.Run:null;
  let plan,expected;
  if(retry){
   const filter=["failed","pending"].includes(v.checkFilter)?v.checkFilter:"";
   expected=checkRetryItems(v.checked.Items,filter);
   plan=await api("archive-checks/"+encodeURIComponent(run.id)+"/retry-preview","POST",{Filter:filter});
  }else{
   if(!v.files.chosen.size)throw Error("请先选择文件或目录");
   plan=await api("archive-points/"+encodeURIComponent(v.files.copy)+"/check-preview","POST",{Target:v.files.dest,Paths:[...v.files.chosen],Recursive:true});
  }
  if(!valid())return;
  if(retry&&(plan.Origin!==run.origin||plan.Copy!==run.copy||plan.RetryOf!==run.id))throw Error("原版本已变化，请重新选择");
  if(retry&&(plan.Destination!==run.destination||!expected.length||plan.Items?.length!==expected.length||
   expected.some(({Path,Digest,Bytes},i)=>plan.Items[i]?.Path!==Path||plan.Items[i].Digest!==Digest||plan.Items[i].Bytes!==Bytes)))
   throw Error("重试范围与原读回明细不符，请刷新报告");
  v.check=plan;v.retryRun=run;
  html=checkPreviewHTML(plan,run);
 }else if(op==="archive-check-review"){
  const r=v.checked.Run;
  if(data.me.Role!=="admin"||!r.warningSince||r.enabled!=="1"||active(r)||!["succeeded","failed"].includes(r.copyState))return;
  const result=await submit("copies/"+encodeURIComponent(r.copy)+(r.copyState==="failed"?"/retry":"/verify"),{});
  if(!valid())return;
  if(!result?.ok)return unconfirmedArchive("整版复核是否入队",button("archive-check-report","核对读回明细",r.id));
  $("#detail").innerHTML="<p>整版复核已入队</p>"+button("archive-check-report","刷新明细",r.id);
  return archiveCommand("archive-check-report",r.id);
 }else if(op==="archive-check-apply"||op==="archive-check-cancel"){
  const apply=op==="archive-check-apply";
  const plan=v.check;
  const result=apply?
   await submit("archive-points/"+encodeURIComponent(plan.Copy)+"/check-apply",{Token:plan.Token}):
   await submit("archive-checks/"+encodeURIComponent(id)+"/cancel",{});
  if(!valid())return;
  if(apply){v.check=null;v.checkCursor=""}
  if(apply?(!plan.ID||result?.id!==plan.ID):!result?.ok){
   const run=apply?plan.ID:id;
   return unconfirmedArchive(apply?"批量读回是否入队":"是否已取消读回",
    (run?button("archive-check-report","核对读回任务 "+esc(run),run):"")+button("archive-check-history","查看读回记录"));
  }
  $("#detail").innerHTML="<p>"+(apply?"批量读回已入队":"已请求取消")+"</p>"+button("archive-check-history","查看记录");
  return archiveCommand("archive-check-report",apply?result.id:id);
 }else if(["archive-dir-open","archive-dir-filter","archive-dir-next","archive-dir-prev","archive-dir-refresh"].includes(op)){
  const first=op==="archive-dir-open",prev=v.directories;
  const key=first?id:prev.data.Review;
  const filter=first?"pending":op==="archive-dir-filter"?id:prev.data.Filter;
  const pages=first||op==="archive-dir-filter"?[""]:[...prev.pages];
  if(op==="archive-dir-next"&&prev.data.Next)pages.push(prev.data.Next);
  if(op==="archive-dir-prev"&&pages.length>1)pages.pop();
  const params=new URLSearchParams({filter,before:pages.at(-1)});
  const result=await readStatus("restore-reviews/"+encodeURIComponent(key)+"/directories?"+params);
  if(!valid())return;
  if(result.Review!==key||result.Filter!==filter)throw Error("目录列表已变化，请重新打开");
  if(filter==="active"&&!result.Counts.active&&v.directories?.submitted){
   v.directories.submitted=false;
   return archiveCommand("archive-dir-filter","all");
  }
  v.directories={data:result,pages,submitted:filter==="active"&&prev?.submitted};
  html=directoryHTML(result,pages);
  watch=filter==="active"&&result.Counts.active>0;
  if(watch)op="archive-dir-refresh";
 }else if(op==="archive-dir-select"||op==="archive-dir-clear"){
  for(const input of document.querySelectorAll("#archiveRestore .review-dir"))input.checked=op==="archive-dir-select";
  return;
 }else if(op==="archive-dir-preview"){
  const dirs=v.directories.data;
  const selected=()=>Array.from(document.querySelectorAll("#archiveRestore .review-dir:checked"),x=>x.value);
  const ids=selected();
  if(!ids.length||ids.length>20)throw Error("请选择 1 至 20 个目录");
  const rows=dirs.Items.filter(r=>ids.includes(r.id));
  if(rows.length!==ids.length||rows.some((r,i)=>r.id!==ids[i]||active(r)||r.blocked))throw Error("目录范围已变化，请刷新");
  const plan=await api("restore-reviews/"+encodeURIComponent(dirs.Review)+"/directories/preview","POST",{Origins:ids});
  if(!valid())return;
  const currentIDs=selected();
  if(currentIDs.length!==ids.length||currentIDs.some((id,i)=>id!==ids[i]))throw Error("已选目录发生变化，请重新预览");
  // A new review may have completed with the same outcome since the list was loaded.
  const fields=["id","copy","pool","destination","published","files","bytes","review","state"];
  if(plan.Review!==dirs.Review||!plan.Token||plan.Items.length!==rows.length||
     rows.some((row,i)=>fields.some(key=>row[key]!==plan.Items[i]?.[key])))
   throw Error("目录范围或复查记录已变化，请刷新验收进度后重新选择");
  v.directories.plan=plan;html=directoryPreviewHTML(plan);
 }else if(op==="archive-dir-apply"){
  const plan=v.directories.plan;
  if(!plan)throw Error("请先预览复查范围");
  const started=await submit("restore-reviews/"+encodeURIComponent(plan.Review)+"/directories/apply",{Token:plan.Token});
  if(!valid())return;
  delete v.directories.plan;
  if(!Array.isArray(started)||started.length!==plan.Items.length||started.some((r,i)=>!r?.id||r.run!==plan.Items[i].id)){
   return unconfirmedArchive("批量复查是否入队",button("archive-dir-filter","核对全部目录","all")+
    plan.Items.map(r=>button("archive-report","核对 archive-"+esc(r.id),r.id)).join(""));
  }
  v.directories.submitted=true;
  $("#detail").innerHTML="<p>已提交 "+started.length+" 个目录复查任务</p>"+button("archive-dir-filter","查看复查进度","active");
  return archiveCommand("archive-dir-filter","active");
 }else if(["archive-file-history","archive-file-next","archive-file-prev","archive-file-toggle","archive-file-refresh"].includes(op)){
  const first=op==="archive-file-history",prev=v.fileHistory;
  const item=first?v.review.Result.Issues.find(i=>i.Recoverable&&String(i.Index)===String(id)):prev.data;
  if(!item)throw Error("请刷新复查报告");
  const key=first?v.review.Run.id:item.Review;
  const pages=first||op==="archive-file-toggle"?[""]:[...prev.pages];
  const published=first?false:op==="archive-file-toggle"?!item.Published:item.Published;
  if(op==="archive-file-next"&&item.Next)pages.push(item.Next);
  if(op==="archive-file-prev"&&pages.length>1)pages.pop();
  const params=new URLSearchParams({published:published?"1":"0"});
  if(pages.at(-1))params.set("before",pages.at(-1));
  const result=await api("restore-reviews/"+encodeURIComponent(key)+"/files/"+item.Index+"?"+params);
  if(!valid())return;
  if(result.Review!==key||result.Path!==item.Path||result.Index!==item.Index||result.Published!==published)throw Error("文件记录已变化，请刷新复查报告");
  v.fileHistory={data:result,pages};
  html=repairFileHTML(result,pages);
 }else if(op==="archive-review-start"||op==="archive-review-cancel"){
  const start=op==="archive-review-start";
  const result=start?
   await submit("archive-restores/"+encodeURIComponent(id)+"/reviews",{PreviousReview:v.report.Reviews?.[0]?.id??""}):
   await submit("restore-reviews/"+encodeURIComponent(id)+"/cancel",{});
  if(!valid())return;
  if(start)v.report=null;
  if(start&&!result?.id)return unconfirmedArchive("复查是否入队",button("archive-report","核对恢复详情",id));
  if(!start&&!result?.ok)return unconfirmedArchive("是否已取消复查",button("archive-review-show","核对复查报告",id));
  $("#detail").innerHTML="<p>"+(start?"目录复查已入队":"已请求取消复查")+"</p>"+button("archive-review-show","查看复查报告",start?result.id:id);
  return archiveCommand("archive-review-show",start?result.id:id);
 }else if(["archive-review-show","archive-review-pending","archive-review-filter","archive-review-search","archive-review-reset","archive-review-next","archive-review-prev"].includes(op)){
  const key=op==="archive-review-show"?id:v.review.Run.id;
  const page=v.review?.Run.id===key?{...v.reviewPage,pages:[...v.reviewPage.pages]}:{filter:"all",query:"",pages:[""],chosen:new Map()};
  if(op==="archive-review-pending"){
   page.pages=[""];page.pending=!page.pending;
  }
  if(op==="archive-review-next")page.pages.push(id);
  if(op==="archive-review-prev"&&page.pages.length>1)page.pages.pop();
  if(op==="archive-review-search"||op==="archive-review-filter"||op==="archive-review-reset"){
   page.pages=[""];
   page.query=op==="archive-review-reset"?"":$("#reviewQuery").value;
   if(op==="archive-review-filter")page.filter=id;
   if(op==="archive-review-reset"){page.filter="all";page.pending=false}
  }
  const params=new URLSearchParams();
  if(page.pending)params.set("pending","1");
  if(page.filter!=="all")params.set("kind",page.filter);
  if(page.query)params.set("q",page.query);
  if(page.pages.at(-1))params.set("from",page.pages.at(-1));
  const report=await readStatus("restore-reviews/"+encodeURIComponent(key)+(params.size?"?"+params:""));
  if(!valid())return;
  if(v.review?.Run.id===key&&reviewLimit)page.limit=reviewLimit.value;
  v.review=report;v.reviewPage=page;watch=active(report.Run);
  if(watch){op="archive-review-show";id=key}
  html=reviewHTML(report,page);
 }else if(["archive-review-page-add","archive-review-page-remove","archive-review-add-all"].includes(op)){
  const page=v.reviewPage;
  if($("#reviewQuery").value!==page.query)throw Error("请先点击搜索路径，确认筛选结果");
  const items=v.review.Result.Issues.filter(x=>x.Recoverable);
  if(op==="archive-review-add-all"){
   const params=new URLSearchParams({kind:page.filter,q:page.query});
   const files=await api("restore-reviews/"+encodeURIComponent(v.review.Run.id)+"/selection?"+params);
   if(!valid())return;
   if($("#reviewQuery").value!==page.query)throw Error("请先点击搜索路径，确认筛选结果");
   if(reviewLimit)page.limit=reviewLimit.value;
   if(!files.length)throw Error("当前筛选范围内没有可恢复的普通文件");
   page.chosen=addReviewFiles(page.chosen,files);
  }else if(op==="archive-review-page-add")page.chosen=addReviewFiles(page.chosen,items);
  else for(const item of items)page.chosen.delete(item.Index);
  html=reviewHTML(v.review,page);
 }else if(op==="archive-review-clear"||op==="archive-review-remove"){
  if(op==="archive-review-clear")v.reviewPage.chosen.clear();
  else v.reviewPage.chosen.delete(Number(id));
  html=reviewHTML(v.review,v.reviewPage);
 }else if(op==="archive-review-batch"){
  const page=v.reviewPage;
  if($("#reviewQuery").value!==page.query)throw Error("请先搜索路径，确认筛选范围");
  const limit=Number(reviewLimit.value);
  if(!Number.isInteger(limit)||limit<1||limit>1000)throw Error("每批文件数应为 1 至 1000 的整数");
  if(page.chosen.size&&!confirm("下一批会按当前筛选自动选择待恢复文件，保留手动勾选供稍后使用。继续预览？"))return;
  const plan=await api("restore-reviews/"+encodeURIComponent(id)+"/next-preview","POST",{Limit:limit,Filter:page.filter,Query:page.query});
  if(!valid())return;
  if($("#reviewQuery").value!==page.query)throw Error("请先搜索路径，确认筛选范围");
  if(Number(reviewLimit.value)!==limit)throw Error("每批文件数发生变化，请重新预览");
  if(!plan.Batch||plan.Batch.Limit!==limit||plan.Review!==id||plan.Copy!==v.review.Run.copy||plan.Origin!==v.review.Run.origin||plan.Destination!==v.review.Run.destination||
    !plan.Scope?.Paths.length||plan.Scope.Files!==plan.Scope.Paths.length||plan.Scope.Files>limit)throw Error("复查范围已变化，请刷新进度");
  page.limit=limit;
  v.plan=plan;html=archivePreviewHTML(plan);
 }else if(op==="archive-review-repair"){
  const chosen=v.reviewPage.chosen;
  const issues=[...chosen.keys()];
  const expected=[...chosen.values()];
  if(!issues.length)throw Error("请选择需要恢复的差异文件");
  const plan=await api("restore-reviews/"+encodeURIComponent(id)+"/repair-preview","POST",{Issues:issues});
  if(!valid())return;
  if(chosen.size!==issues.length||issues.some((index,i)=>chosen.get(index)!==expected[i]))throw Error("已选文件发生变化，请重新预览");
  if(!plan.Scope||plan.Review!==id||plan.Copy!==v.review.Run.copy||plan.Origin!==v.review.Run.origin||plan.Destination!==v.review.Run.destination||JSON.stringify(plan.Scope.Paths)!==JSON.stringify(expected))throw Error("复查范围已变化，请重新核对");
  v.plan=plan;html=archivePreviewHTML(plan);
 }else if(op==="archive-filter"){
  v.historyFilter=id;
  return archiveCommand("archive-history");
 }else if(op==="archive-history"){
  const q=new URLSearchParams();
  if(id)q.set("before",id);
  if(v.historyFilter&&v.historyFilter!=="all")q.set("filter",v.historyFilter);
  const result=await readStatus("archive-restores"+(q.toString()?"?"+q:""));
  if(!valid())return;
  v.report=null;
  v.cursor=id;watch=result.Items.some(r=>active(r)||active({state:r.reviewState}));
  html=archiveHistoryHTML(result,id,v.historyFilter);
 }else if(op==="archive-report"){
  const report=await readStatus("archive-restores/"+encodeURIComponent(id));
  if(!valid())return;
  const previous=v.report?.Run;
  reportStart=previous?.id!==id||(previous.state!==report.Run.state&&["failed","interrupted"].includes(report.Run.state));
  v.retryDest=previous?.id===id&&report.RetryAvailable?(retrySelect?.value??v.retryDest):undefined;
  v.report=report;watch=active(report.Run)||Boolean(report.NextRetry&&active(report.NextRetry))||report.Reviews?.some(active);
  html=archiveReportHTML(report,v.cursor,v.retryDest);
 }else if(op==="archive-bases"||op==="archive-morebases"){
  const copy=op==="archive-bases"?id:v.bases.Current.Copy;
  const dest=op==="archive-bases"?selectedArchiveDest():v.bases.Current.Destination;
  const before=op==="archive-morebases"?id:"";
  const bases=await api("archive-points/"+encodeURIComponent(copy)+"/bases?target="+encodeURIComponent(dest)+(before?"&before="+encodeURIComponent(before):""));
  if(!valid())return;
  if(bases.Current.Copy!==copy||bases.Current.Destination!==dest)throw Error("对比版本或目标已变化，请重新选择");
  v.bases=bases;
  html=archiveBasesHTML(bases,before);
 }else if(["archive-compare","archive-diffpage","archive-difffind","archive-difffilter"].includes(op)){
  const current=v.bases.Current;
  const f=op==="archive-compare"?{copy:current.Copy,dest:current.Destination,base:v.bases.Items.find(x=>x.id===id),current,query:"",filter:"",chosen:new Set()}:{...v.files};
  f.offset=op==="archive-diffpage"?Number(id):0;
  if(op==="archive-difffind")f.query=$("#archiveDiffQuery").value;
  if(op==="archive-difffilter")f.filter=id;
  const page=await api("archive-points/"+encodeURIComponent(f.copy)+"/compare","POST",{Base:f.base.id,Target:f.dest,Query:f.query,Filter:f.filter,Offset:f.offset});
  if(!valid())return;
  f.page=page;v.files=f;
  html=archiveDiffHTML(f);
 }else if(op==="archive-timeline"||op==="archive-timeline-page"){
  const f=v.files;
  const request=op==="archive-timeline"?{copy:f.base?f.base.id:f.copy,path:f.page.Items[Number(id)].Path,before:""}:{...v.pathRequest,before:id};
  const result=await api("archive-points/"+encodeURIComponent(request.copy)+"/timeline","POST",{Target:f.dest,Path:request.path,Before:request.before});
  if(!valid())return;
  v.pathRequest=request;v.timeline=result;
  html=archiveTimelineHTML(result,request.before);
 }else if(op==="archive-timeline-back"){
  html=archiveTimelineHTML(v.timeline,v.pathRequest.before);
 }else if(op==="archive-check-file"||op==="archive-path-preview"){
  const item=v.timeline.Items[Number(id)],f=v.files;
  const url="archive-points/"+encodeURIComponent(item.Copy);
  if(op==="archive-check-file"){
   item.Verified=false;
   $("#detail").innerHTML=archiveTimelineHTML(v.timeline,v.pathRequest.before,Number(id));
   try{
    const result=await api(url+"/verify-file","POST",{Target:f.dest,Path:v.timeline.Path});
    if(!valid())return;
    if(!result.Verified||result.Origin!==item.Origin||result.Digest!==item.Digest)throw Error("读回结果与历史记录不符，请刷新");
    item.Verified=true;item.WarningSince=result.WarningSince;
   }catch(err){
    if(!valid())return;
    $("#detail").innerHTML=archiveTimelineHTML(v.timeline,v.pathRequest.before);
    throw err;
   }
   html=archiveTimelineHTML(v.timeline,v.pathRequest.before);
  }else{
   const plan=await api(url+"/selection","POST",{Target:f.dest,Paths:[v.timeline.Path]});
   if(!valid())return;
   if(plan.Origin!==item.Origin)throw Error("来源版本已变化，请重新查看历史");
   v.plan={...plan,fromHistory:true};html=archivePreviewHTML(v.plan);
  }
 }else if(op==="archive-selection"){
  const f=v.files;
  if(!f.chosen.size)throw Error("请先选择文件或目录");
  const body={Target:f.dest,Paths:[...f.chosen]};
  if(f.base)body.Base=f.base.id;
  if(f.reference){body.Base=f.reference.Copy;body.Origin=f.reference.Origin}
  const p=await api("archive-points/"+encodeURIComponent(f.copy)+(f.base?"/previous":f.reference?"/alternative-preview":"/selection"),"POST",body);
  if(!valid())return;
  if(p.Destination!==f.dest||p.Copy!==(f.base?.id??f.copy)||JSON.stringify(p.Scope?.Paths)!==JSON.stringify(body.Paths)||
    f.base&&(p.Origin!==f.base.origin||p.Scope.ComparedWith!==f.current.Origin)||
    f.reference&&(p.Origin!==f.reference.Origin||p.Reference!==f.reference.Copy))
   throw Error("副本、目标或恢复范围已变化，请重新核对");
  v.plan=p;html=archivePreviewHTML(p);
 }else if(op==="archive-edit"||op==="archive-clear"||op==="archive-remove"||op==="archive-pick"){
  const f=v.files;
  if(op==="archive-clear")f.chosen.clear();
  if(op==="archive-remove")f.chosen.delete([...f.chosen][Number(id)]);
  if(op==="archive-pick"){
   const path=f.page.Items[Number(id)].Path;
   if(f.chosen.has(path))f.chosen.delete(path);
   else if(f.chosen.size<100)f.chosen.add(path);
   else throw Error("一次最多选择 100 个路径");
  }
  html=f.base?archiveDiffHTML(f):archiveFilesHTML(f);
 }else if(["archive-files","archive-alt-files","archive-dir","archive-up","archive-root","archive-find","archive-filepage"].includes(op)){
  const f=["archive-files","archive-alt-files"].includes(op)?{copy:id,dest:selectedArchiveDest(),chosen:new Set(),dir:"",query:""}:{...v.files};
  if(op==="archive-alt-files"){f.reference=v.alternatives.list;v.alternatives.dest=f.dest}
  f.offset=0;
  if(op==="archive-dir"){f.dir=f.page.Items[Number(id)].Path;f.query=""}
  if(op==="archive-up")f.dir=f.dir.split("/").slice(0,-1).join("/");
  if(op==="archive-root"){f.dir="";f.query=""}
  if(op==="archive-find"){f.query=$("#archiveFileQuery").value;f.dir=""}
  if(op==="archive-filepage")f.offset=Number(id);
  const result=await api("archive-points/"+encodeURIComponent(f.copy)+"/explore","POST",{Target:f.dest,Dir:f.dir,Query:f.query,Offset:f.offset});
  if(!valid())return;
  f.page=result;v.files=f;
  html=archiveFilesHTML(f);
 }else if(op==="archive-preview"){
  const dest=selectedArchiveDest();
  const p=await api("archive-points/"+encodeURIComponent(id)+"/preview","POST",{Target:dest});
  if(!valid())return;
  if(p.Copy!==id||p.Destination!==dest||p.Scope)throw Error("副本、目标或恢复范围已变化，请重新核对");
  v.plan=p;html=archivePreviewHTML(p);
 }else if(op==="archive-stop"){
  v.writing=true;
  let failure;
  try{await api("archive-restores/"+encodeURIComponent(id)+"/stop","POST",{})}
  catch(e){failure=e}
  finally{v.writing=false}
  if(!valid())return;
  await archiveCommand("archive-report",id);
  if(failure&&archiveView===v&&v.seq===seq+1&&dialog.open)$("#dialogError").textContent=failure.message;
  return;
 }else if(op==="archive-apply"||op==="archive-cancel"){
  const apply=op==="archive-apply";
  const plan=v.plan;
  const result=apply?
   await submit("archive-points/"+encodeURIComponent(plan.Copy)+"/apply",{Token:plan.Token}):
   await submit("archive-restores/"+encodeURIComponent(id)+"/cancel",{});
  if(!valid())return;
  if(apply){
   v.plan=null;
   if(plan.Review&&v.reviewPage?.pending)v.reviewPage.pages=[""];
  }
  if(apply?(!plan.ID||result?.id!==plan.ID):!result?.ok){
   const run=apply?plan.ID:id;
   v.historyFilter="all";
   return unconfirmedArchive(apply?"副本恢复是否入队":"是否已取消恢复",
    (run?button("archive-report","核对 archive-"+esc(run),run):"")+button("archive-history","查看恢复记录"));
  }
  $("#detail").innerHTML="<p>"+(apply?"副本恢复已入队":"已取消排队")+"</p>"+button("archive-history","查看记录");
  if(apply){
   if(plan.RetryOf||plan.Review)return archiveCommand("archive-report",result.id);
   v.historyFilter="all";
  }
  return archiveCommand("archive-history",apply?"":v.cursor);
 }else{
  const search=op==="archive-search"?$("#archiveFind").value.trim():v.q;
  const q=new URLSearchParams();
  if(search)q.set("q",search);
  const cursor=op==="archive-next"?id:"";
  if(cursor)q.set("before",cursor);
  const points=await api("archive-points"+(q.toString()?"?"+q:""));
  if(!valid())return;
  v.q=search;
  html=archiveListHTML(points,search,cursor,destSelect?.value??v.dest);
 }
 }catch(err){
  if(!valid())return;
  if(!statusFailed||opening)throw err;
  if([401,403,404].includes(err.status)){
   stopArchiveView();
   $("#detail").replaceChildren();
   $("#dialogError").textContent="记录不存在或权限已变更。";
  }else if(!err.status||err.status>=500||[408,429].includes(err.status)){
   $("#dialogError").textContent="任务状态暂时不可用，正在重连。当前内容可能已过期。";
   schedule();
  }else throw err;
  return;
 }
 $("#dialogError").textContent="";
 if(opening)show(op==="archive-check-history"?"我的批量读回":"异地副本恢复与读回",html);
 else {
  const scroll=op==="archive-pick"?$("#archiveRestore .scroll")?.scrollTop:0;
  $("#detail").innerHTML=html;
  if(scroll)$("#archiveRestore .scroll").scrollTop=scroll;
  if(reportStart||!["archive-pick","archive-remove","archive-history","archive-report","archive-check-history","archive-check-report"].includes(op))dialog.scrollTop=0;
 }
 if(watch)schedule();
}

function archiveScopeHTML(scope){
 if(!scope)return "<p>恢复范围 · 整个版本</p>";
 const compared=scope.ComparedWith?"<p>对比版本 "+esc(scope.ComparedWith)+" · 从基准版本找回</p>":"";
 const paths=scope.ComparedWith?scope.Paths.map((x,i)=>"["+changes[scope.Changes[i]]+"] "+x):scope.Paths;
 return compared+(scope.MissingFrom?"<p>找回对比版本 "+esc(scope.MissingFrom)+" 中缺失的路径</p>":"")+"<p>选中 "+scope.Paths.length+" 个路径 · 含父目录共 "+scope.Entries+" 项 · 普通文件 "+scope.Files+" 个 · "+size(scope.Bytes)+"</p>"+
  selectionSummary(paths)+'<p class="hint">只校验所读分卷和恢复文件。整份副本完整性请通过副本复核确认。</p>';
}

function archiveFilesHTML(f){
 const rows=f.page.Items.map((x,i)=>[
  x.Kind==="link"?"链接":button("archive-pick",f.chosen.has(x.Path)?"已选 · 移除":"选择",String(i),f.chosen.has(x.Path)?"primary":""),
  pathHTML(f.query?x.Path:x.Path.split("/").at(-1))+(x.Kind==="dir"?button("archive-dir","打开",String(i)):""),
  x.Kind==="dir"?"目录":x.Kind==="link"?"链接":size(x.Bytes),new Date(x.Modified).toLocaleString("zh-CN"),button("archive-timeline","路径历史",String(i))
 ]);
 const picked=[...f.chosen].map((path,i)=>"<li>"+pathHTML(path)+button("archive-remove","移除",String(i))+"</li>").join("");
 return '<section id="archiveRestore"><h3>副本文件 · 隔离目标 '+esc(f.dest)+'</h3>'+
  '<div class="file-tools"><input type="search" aria-label="在副本中搜索路径" id="archiveFileQuery" value="'+esc(f.query)+'" placeholder="在整个副本中搜索路径">'+button("archive-find","搜索")+button("archive-root","根目录")+(f.dir?button("archive-up","上级目录"):"")+"</div>"+
  (f.page.Hidden?'<p class="alert">有 '+f.page.Hidden+" 个非 UTF-8 路径无法显示，选择父目录会包含这些条目。</p>":"")+
  table(f.query?"搜索结果":pathLabel("/"+f.dir),["选择","名称","类型或大小","修改时间","历史"],rows,"没有匹配的条目")+
  '<div class="pager">'+(f.offset?button("archive-filepage","上一页",String(f.offset-100)):"")+"第 "+(f.offset/100+1)+" 页"+(f.page.Next?button("archive-filepage","下一页",String(f.page.Next)):"")+"</div>"+
  '<p class="hint">可跨页选择。恢复目录会包含全部子项。批量读回会展开目录、跳过链接，展开去重后最多 1000 个普通文件，每 100 个一批，不写入恢复目录。</p>'+
  (picked?'<ol class="selected-paths">'+picked+"</ol>":"")+
  '<div class="pager">'+button("archive-first","返回副本列表")+(picked?button("archive-clear","清空选择")+button("archive-check-preview","批量读回")+(f.reference?"":button("archive-alt-selected","从同版本副本恢复",f.copy)):"")+button("archive-selection","预览所选 · "+f.chosen.size,"","primary")+"</div></section>";
}

function archiveReportHTML({Run:r,Scope:s,Result:x,Progress,Reviews=[],CanReview,ScopeUnconfirmed,RetryAvailable,Destinations:dest=[],NextRetry:next},before,selected=r.destination){
 const counts=archivePublishedCounts(r,x);
 const retryDest=RetryAvailable&&dest.length?'<label>重试隔离目标<select id="archiveRetryDest">'+
  (dest.includes(selected)?"":'<option value="" disabled selected>原目标不可用，请重新选择</option>')+
  dest.map(d=>'<option value="'+esc(d)+'"'+(d===selected?" selected":"")+'>'+esc(d)+"</option>").join("")+"</select></label>":"";
 return '<section id="archiveRestore"><h3>恢复详情 · '+esc(r.name)+"</h3><p>"+esc(r.pool)+" · "+esc(r.origin)+" → "+esc(r.destination)+" / archive-"+esc(r.id)+"</p>"+
  (r.review?button("archive-review-show","来源复查报告",r.review):"")+
  (r.retryOf?button("archive-report","查看原任务",r.retryOf):"")+
  (next?"<p>最近一次重试 · "+esc(next.pool)+" → "+esc(next.destination)+" "+badge(next.state)+button("archive-report","查看重试任务",next.id)+"</p>":"")+
  (r.reference?"<p>原副本 #"+esc(r.reference)+" · 实际恢复副本 #"+esc(r.copy)+"</p>":"")+
  '<p>'+when(r.created)+" 至 "+when(r.ended)+" · "+badge(r.state)+" "+progress(r)+"</p>"+archiveCounters(Progress)+
  (ScopeUnconfirmed?'<p class="alert">无法核对原恢复范围，请从副本列表重新选择版本和路径。</p>':archiveScopeHTML(s))+
  (r.state==="stopped"&&!ScopeUnconfirmed?'<p class="hint">已停止，未发布隔离目录。重试会按原范围从头恢复。</p>':"")+
  (counts?"<p>"+counts+"</p>":"")+
  (x?.Notes?.length?'<details open><summary>提示明细，最多 100 条</summary><ol class="restore-notes">'+x.Notes.map(n=>"<li>"+esc(n)+"</li>").join("")+"</ol></details>":"")+
  (!x&&!Progress?'<p class="hint">此记录没有读回统计。</p>':"")+
  reviewHistoryHTML(r,Reviews,CanReview)+
  (RetryAvailable&&["failed","interrupted"].includes(r.state)?'<p class="hint">重试会创建新目录，请先核对原恢复目录和存储状态。</p>':"")+
  (active(r)||next&&active(next)?'<p class="hint">任务状态每 3 秒刷新。</p>':"")+retryDest+
  '<div class="pager">'+button("archive-history","返回记录",before)+button("archive-report","刷新详情",r.id)+
  archiveStopButton(r)+
  (retryDest?button("archive-retry",s?"原池重试所选路径":"原池重试整版",r.id):"")+
  (RetryAvailable?button("archive-alt-restore",s?"换池重试所选路径":"换池重试整版",r.copy):"")+button("archive-export","导出 JSON")+"</div></section>";
}

function archiveBudgetHTML(b){
 if(!b)return "";
 // A measured volume with no free inodes cannot pass the restore preflight.
 const freeInodes=b.FreeInodes>0?esc(b.FreeInodes):"未报告";
 return table("隔离目录容量预检",["普通文件","预计写入（含条目开销）","可用空间","所需 inode / 可用 inode"],[
  [esc(b.Files),size(b.Estimate),size(b.Free),esc(b.Inodes)+" / "+freeInodes]
 ])+'<p class="hint">'+(b.Warning?"工作卷空间或 inode 使用率已达到 80%，请核对余量。":"")+"预检不预留空间，任务启动时会再次检查。</p>";
}

function archiveBasesHTML(b,before){
 const p=b.Current;
 return '<section id="archiveRestore"><h3>选择基准版本 · '+esc(p.Name)+'</h3>'+
  '<p>对比版本 · '+when(p.Time)+" · "+esc(p.Pool)+"<small>"+esc(p.Origin)+"</small></p>"+
  '<p class="hint">查找误删文件时，选择删除之前的版本作为基准。请按数据时间核对先后顺序。</p>'+
  table("同一任务的其他副本",["数据时间","副本池","版本","逻辑大小","操作"],b.Items.map(x=>[
   when(x.time),esc(x.pool)+readbackWarning(x.warningSince),esc(x.origin),size(x.bytes),button("archive-compare","作为基准",x.id)
  ]),"没有其他可对比的版本")+
  '<div class="pager">'+button("archive-first","返回副本列表")+(before?button("archive-morebases","回到首页"):"")+(b.Next?button("archive-morebases","更早记录",b.Next):"")+"</div></section>";
}

function archiveDiffHTML(f){
 const item=x=>x?(x.Kind==="link"?"链接":x.Kind==="dir"?"目录":size(x.Bytes))+"<small>"+new Date(x.Modified).toLocaleString("zh-CN")+"</small>":"—";
 const rows=f.page.Items.map((x,i)=>[
  pathHTML(x.Path)+matchedPath(x),esc(changes[x.Change])+attributeChanges(x.Before?.Attributes,x.After?.Attributes),item(x.Before),item(x.After),
  (x.Before&&(x.Before.Kind==="file"||x.Change==="deleted"&&x.Before.Kind==="dir")?button("archive-pick",f.chosen.has(x.Path)?"已选 · 移除":x.Change==="deleted"?"选择找回":"选择旧版",String(i),f.chosen.has(x.Path)?"primary":""):"")+
  button("archive-timeline","路径历史",String(i))
 ]);
 const filters=Object.entries({"":"全部",...changes}).map(([k,label])=>
  button("archive-difffilter",label+(k?" "+Number(f.page.Counts[k]||0):""),k,f.filter===k?"primary":"")).join("");
 const picked=[...f.chosen].map((x,i)=>"<li>"+pathHTML(x)+button("archive-remove","移除",String(i))+"</li>").join("");
 return '<section id="archiveRestore"><h3>基准版本 → 对比版本 · '+esc(f.current.Name)+"</h3>"+
  table("对比方向",["版本","数据时间","副本池","源版本 ID"],[
   ["基准 · 找回来源",when(f.base.time),esc(f.base.pool),esc(f.base.origin)],
   ["对比",when(f.current.Time),esc(f.current.Pool),esc(f.current.Origin)]
  ])+
  '<div class="file-tools"><input type="search" id="archiveDiffQuery" aria-label="搜索差异路径" placeholder="搜索差异路径" value="'+esc(f.query)+'">'+button("archive-difffind","搜索")+"</div>"+
  '<div class="pager">'+filters+"</div>"+
  (f.page.Hidden?'<p class="alert">两份清单共隐藏 '+f.page.Hidden+" 条非 UTF-8 路径。</p>":"")+
  table("路径差异",["路径","变化","基准","对比","找回"],rows,"当前条件没有差异")+
  '<div class="pager">'+(f.offset?button("archive-diffpage","上一页",String(f.offset-100)):"")+"第 "+(f.offset/100+1)+" 页"+(f.page.Next?button("archive-diffpage","下一页",String(f.page.Next)):"")+"</div>"+
  '<p class="hint">已删除表示路径仅存在于基准版本。可以一并选择缺失路径和已变化的旧版普通文件，从基准版本恢复到隔离目标 '+esc(f.dest)+"。选中目录会包含所有子项。</p>"+
  (picked?'<ol class="selected-paths">'+picked+"</ol>":"")+
  '<div class="pager">'+button("archive-morebases","重选基准")+(picked?button("archive-clear","清空选择"):"")+button("archive-selection","预览找回 · "+f.chosen.size,"","primary")+"</div></section>";
}

function archiveTimelineHTML(t,before,checking=-1){
 const states={...changes,first:"最早记录",absent:"均无此路径",unchanged:"未变",unavailable:"清单不可读",unknown:"无法比较"};
 const rows=t.Items.map((r,i)=>{
  const file=r.Item?.Kind==="file";
  let actions="";
  if(checking===i)actions='<span role="status">正在读回核对…</span>';
  else if(checking<0){
   if(file)actions+=button("archive-check-file",r.Verified?"再次核对":"单文件读回",String(i));
   if(file||r.Item?.Kind==="dir")actions+=button("archive-path-preview","预览恢复",String(i));
  }
  return [when(r.Time)+"<small>"+esc(r.Origin)+"</small>"+readbackWarning(r.WarningSince),esc(states[r.Change]),
   r.Item?(file?size(r.Item.Bytes):r.Item.Kind==="dir"?"目录":"链接")+"<small>"+new Date(r.Item.Modified).toLocaleString("zh-CN")+"</small>":r.Change==="unavailable"?"未知":"不存在",
   (r.Verified?'<span class="tag succeeded">读回通过</span>':"")+(file?'<details><summary>SHA-256</summary><small>'+esc(r.Digest)+"</small></details>":"—"),actions||"—"];
 });
 return '<section id="archiveRestore"><h3>路径历史 · '+esc(t.Name)+" → "+esc(t.Pool)+'</h3><p>'+pathHTML(t.Path)+'</p>'+
  '<p class="hint">同一复制任务按数据时间从新到旧排列，每行与上一份更早的副本比较。摘要来自签名清单。单文件读回会重新读取对应分卷，不写入恢复目录。</p>'+
  table("历史版本",["数据时间 / 源版本","变化","类型 / 修改时间","内容核对","操作"],rows,"暂无可用记录")+
  '<div class="pager">'+button("archive-edit","返回原列表")+(before?button("archive-timeline-page","最新记录"):"")+(t.Next?button("archive-timeline-page","更早记录",t.Next):"")+'</div></section>';
}

function checkPage(items,index,op){
 const count=Math.ceil(items.length/100);
 const page=Math.max(0,Math.min(Number(index)||0,count-1));
 const pager=count>1?'<div class="pager">'+(page?button(op,"上一页",String(page-1)):"")+
  "第 "+(page+1)+" / "+count+" 页 · 共 "+items.length+" 项"+(page+1<count?button(op,"下一页",String(page+1)):"")+"</div>":"";
 return {rows:items.slice(page*100,page*100+100),pager};
}
function checkPreviewHTML(p,run,index=0){
 const page=checkPage(p.Items,index,"archive-check-plan-page");
 return '<section id="archiveRestore"><h3>核对批量读回范围</h3><p>'+esc(p.Name)+" · "+esc(p.Pool)+" · "+esc(p.Origin)+"</p>"+
  "<p>"+(p.Directories?"选中 "+esc(p.Directories)+" 个目录 · ":"")+p.Items.length+" 个文件 · 逻辑大小 "+size(p.Bytes)+"</p>"+
  (p.SkippedLinks?'<p class="alert">已跳过 '+esc(p.SkippedLinks)+" 个符号链接，链接目标不会被跟随。</p>":"")+
  "<p>预计读取 "+esc(p.Parts)+" 个分卷 · "+size(p.ReadBytes)+" · 有效至 "+when(p.Expires)+"</p>"+
  '<p class="hint">共享分卷只计算一次。预估不含清单、重试和协议开销。</p>'+
  '<p class="hint">只读所需分卷，核对文件 SHA-256。不写入恢复目录，不更新整版复核时间。</p>'+
  (p.Batches>1?"<p>分 "+esc(p.Batches)+" 批执行，每批最多 "+esc(p.BatchSize)+" 个文件。确认后将提交全部页面。</p>":"")+
  page.pager+table("签名清单",["路径","大小","预期 SHA-256"],page.rows.map(x=>[pathHTML(x.Path),size(x.Bytes),"<small>"+esc(x.Digest)+"</small>"]))+
  '<div class="pager">'+(run?button("archive-check-report","返回原报告",run.id):button("archive-edit","修改选择"))+
  button("archive-check-apply","确认批量读回","","primary")+"</div></section>";
}
function checkProgress(r){
 const done=Number(r.passed)+Number(r.failed);
 const bytes=Number(r.plannedBytes)>0?
  '<progress aria-label="分卷校验字节数" value="'+Number(r.readBytes)+'" max="'+Number(r.plannedBytes)+'"></progress>'+
  '<small>分卷通过 '+esc(r.readParts)+"/"+esc(r.parts)+" · "+size(r.readBytes)+" / "+size(r.plannedBytes)+"</small>":
  r.plannedBytes==="0"?"<small>仅空文件，无需读取数据分卷</small>":"";
 return bytes+'<progress aria-label="已处理文件数" value="'+done+'" max="'+Number(r.total)+'"></progress> 文件 '+done+"/"+esc(r.total)+
  "<small>通过 "+esc(r.passed)+" · 失败 "+esc(r.failed)+"</small><small>"+esc(r.phase)+"</small>";
}
function checkCancel(r){
 return ["queued","running"].includes(r.state)?button("archive-check-cancel","取消读回",r.id):"";
}
function checkHistoryHTML(list,before){
 const rows=list.Items.map(r=>[when(r.created)+"<small>"+esc(r.name)+" · "+esc(r.pool)+"</small><small>"+esc(r.origin)+"</small>",
  badge(r.state)+"<small>"+when(r.ended)+"</small>"+readbackWarning(r.warningSince),checkProgress(r),button("archive-check-report","查看明细",r.id)+checkCancel(r)]);
 return '<section id="archiveRestore">'+table("我的批量读回",["提交时间 / 版本","状态 / 结束时间","处理进度","操作"],rows,"尚无批量读回记录")+
  '<div class="pager">'+button("archive-check-history","最新记录")+(before?button("archive-check-history","刷新本页",before):"")+
  (list.Next?button("archive-check-history","更早记录",list.Next):"")+"</div></section>";
}
function checkReviewHTML(r){
 if(!r.warningSince)return "";
 let action="请联系管理员或备份运维安排整版复核。";
 if(r.enabled==="0")action="复制已暂停，请联系管理员恢复复制。";
 else if(["queued","running"].includes(r.copyState))action="整版复核"+esc(labels[r.copyState])+"，每 3 秒刷新。";
 else if(active(r))action="请等批量任务结束后再安排整版复核。";
 else if(data?.me.Role==="admin"&&["succeeded","failed"].includes(r.copyState))action=button("archive-check-review",r.copyState==="failed"?"重试整版复核":"安排整版复核");
 return '<div class="alert">副本 #'+esc(r.copy)+readbackWarning(r.warningSince)+"<p>此处显示副本当前风险。所选文件通过后仍需整版复核。</p>"+action+button("archive-alt-report","查找同版本副本",r.copy)+"</div>";
}
function checkRetryItems(items,filter){
 return items.filter(x=>filter==="failed"||filter==="pending"?x.State===filter:x.State==="failed"||x.State==="pending");
}
function checkReportHTML({Run:r,Items:items},before,filter="all",index=0){
 const scope=checkRetryItems(items,filter);
 const page=checkPage(filter==="all"?items:scope,index,"archive-check-page");
 const filters=Object.entries({all:"全部",unresolved:"失败和未完成",failed:"仅失败",pending:"仅未完成"}).map(([key,label])=>
  button("archive-check-filter",label,key,filter===key?"primary":"")).join("");
 const rows=page.rows.map(x=>[pathHTML(x.Path),size(x.Bytes),"<small>"+esc(x.Digest)+"</small>",
  (x.State==="passed"?'<span class="tag succeeded">通过</span>':x.State==="failed"?'<span class="tag failed">失败</span>':"未完成")+"<small>"+esc(x.Detail)+"</small>"]);
 return '<section id="archiveRestore"><h3>批量读回 · '+esc(r.name)+"</h3><p>"+esc(r.pool)+" · "+esc(r.origin)+" · "+badge(r.state)+"</p>"+
  "<p>"+when(r.created)+" 至 "+when(r.ended)+"</p>"+checkReviewHTML(r)+checkProgress(r)+
  (r.logicalBytes?"<p>选中目录 "+esc(r.directories)+" 个 · 跳过链接 "+esc(r.skippedLinks)+" 个 · 文件逻辑大小 "+size(r.logicalBytes)+"</p>":"")+
  '<p class="hint">分卷进度按已通过长度和摘要核对的字节数统计。仅任务成功时确认整批所选文件通过。'+(active(r)?"每 3 秒刷新。":"导出包含所有文件路径和预期摘要。")+"</p>"+
  '<div class="pager">'+button("archive-check-history","返回读回记录",before)+button("archive-check-report","刷新明细",r.id)+checkCancel(r)+
  (r.retryOf?button("archive-check-report","查看原报告",r.retryOf):"")+
  (!active(r)?button("archive-check-export","导出 JSON")+(scope.length?button("archive-check-retry","预览重试 "+scope.length+" 项"):""):"")+"</div>"+
  (!active(r)&&items.some(x=>x.State!=="passed")?'<div class="pager">'+filters+"</div><small>重试覆盖当前筛选下所有页面的失败或未完成项。</small>":"")+
  page.pager+table("逐文件读回",["路径","大小","预期 SHA-256","结果"],rows,"当前筛选没有匹配文件")+"</section>";
}
