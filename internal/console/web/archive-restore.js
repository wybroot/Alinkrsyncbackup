"use strict";

let archiveView=null;
function stopArchiveView(){
 if(archiveView)clearTimeout(archiveView.timer);
 archiveView=null;
}
function archiveButtons(){
 const available=data.destinations?.some(d=>d.type==="隔离目录");
 return '<div class="pager">'+(available?button("archive-open","从异地副本恢复"):"")+button("archive-records","我的副本恢复记录")+"</div>";
}
function archiveListHTML(v,q,before){
 const rows=v.Items.map(r=>[
  esc(r.name)+"<small>"+esc(r.pool)+"</small>",when(r.time)+"<small>"+esc(r.origin)+"</small>",
  size(r.bytes),when(r.checked),r.busy==="1"?"已有恢复任务":button("archive-files","浏览文件",r.id)+button("archive-preview","整版预览",r.id)
 ]);
 return '<section id="archiveRestore"><div class="file-tools"><input type="search" id="archiveFind" aria-label="查找副本" placeholder="任务名、存储池或版本 ID" value="'+esc(q)+'">'+button("archive-search","查找")+"</div>"+
  '<label>隔离恢复目标<select id="archiveDest">'+v.Destinations.map(d=>'<option value="'+esc(d)+'">'+esc(d)+"</option>").join("")+"</select></label>"+
  '<p class="hint">可按路径或整版恢复到新目录。列表取自控制库，执行时重新验证归档和可用空间。</p>'+
  table("已读回通过的副本",["任务 / 副本池","数据时间 / 源版本","逻辑大小","上次读回","操作"],rows,"没有符合条件的副本")+
  '<div class="pager">'+button("archive-history","我的恢复记录")+(before?button("archive-first","回到首页"):"")+(v.Next?button("archive-next","更早副本",v.Next):"")+"</div></section>";
}
function archivePreviewHTML(p){
 return '<section id="archiveRestore"><h3>核对恢复范围</h3>'+
  table("来源副本",["任务 / 存储池","源版本 / 数据时间","整版大小","上次读回"],[[esc(p.Name)+"<small>"+esc(p.Pool)+"</small>",esc(p.Origin)+"<small>"+when(p.Time)+"</small>",size(p.Bytes),when(p.Checked)]])+
  archiveScopeHTML(p.Scope)+
  '<p>隔离目标 · '+esc(p.Destination)+"<small>新目录 archive-"+esc(p.ID)+"</small></p>"+
  '<p class="hint">不覆盖已有目录。'+(p.Owners?"按配置尝试还原属主。":"未启用属主还原。")+"请核对目标容量。预览有效至 "+when(p.Expires)+"。</p>"+
  '<div class="pager">'+(p.Scope?button("archive-edit","修改选择"):button("archive-first","返回副本列表"))+button("archive-apply",p.Scope?"确认按路径恢复":"确认整版恢复","","primary")+"</div></section>";
}
function archiveHistoryHTML(v,before){
 const rows=v.Items.map(r=>[
  when(r.created)+"<small>"+esc(r.name)+" · "+esc(r.pool)+"</small><small>"+esc(r.origin)+"</small>",
  esc(r.destination)+"<small>archive-"+esc(r.id)+"</small>",
  badge(r.state)+"<small>"+when(r.ended)+"</small>",progress(r)+"<small>已恢复 "+esc(r.restored)+" 项 · 提示 "+esc(r.warnings)+" 条</small>",
  button("archive-report","恢复详情",r.id)+(r.state==="queued"?button("archive-cancel","取消排队",r.id):"")
 ]);
 return '<section id="archiveRestore">'+table("我的副本恢复记录",["提交时间 / 版本","目标 / 目录名","状态 / 结束时间","阶段与结果","操作"],rows,"尚无恢复记录")+
  '<p class="hint">排队和执行中每 3 秒刷新。部分完成时请核对权限、属主、时间及符号链接。中断时请先检查目标目录。</p>'+
  '<div class="pager">'+button("archive-history","最新记录")+(before?button("archive-history","刷新本页",before):"")+(v.Next?button("archive-history","更早记录",v.Next):"")+"</div></section>";
}

async function archiveCommand(op,id=""){
 if(page!=="versions"||!["admin","restorer"].includes(data?.me.Role))return;
 const opening=op==="archive-open"||op==="archive-records";
 if(opening){
  stopArchiveView();
  archiveView={csrf:data.me.CSRF,seq:0,q:""};
  op=op==="archive-open"?"archive-first":"archive-history";
 }
 const v=archiveView;
 if(!v||v.writing||(!opening&&!dialog.open))return;
 if(op==="archive-apply"&&(!v.plan||!confirm("确认从 "+v.plan.Pool+(v.plan.Scope?" 恢复选中的 "+v.plan.Scope.Paths.length+" 个路径到 ":" 恢复整个版本到 ")+v.plan.Destination+" 的新目录？")))return;
 if(op==="archive-cancel"&&!confirm("取消仍在排队的副本恢复？"))return;
 clearTimeout(v.timer);
 const seq=++v.seq;
 const current=()=>archiveView===v&&seq===v.seq&&v.csrf===data?.me.CSRF&&page==="versions";
 const valid=()=>current()&&Boolean(dialog.open)!==opening;
 $("#dialogError").textContent="";
 let html,watch=false;
 if(op==="archive-history"){
  const result=await api("archive-restores"+(id?"?before="+encodeURIComponent(id):""));
  if(!valid())return;
  v.cursor=id;watch=result.Items.some(active);
  html=archiveHistoryHTML(result,id);
 }else if(op==="archive-report"){
  const report=await api("archive-restores/"+encodeURIComponent(id));
  if(!valid())return;
  v.report=report;
  html=archiveReportHTML(report,v.cursor);
 }else if(op==="archive-export"){
  const a=document.createElement("a");
  a.download="archive-restore-"+v.report.Run.id+".json";
  a.href=URL.createObjectURL(new Blob([JSON.stringify(v.report,null,2)],{type:"application/json"}));
  a.click();setTimeout(()=>URL.revokeObjectURL(a.href),60000);
  return;
 }else if(op==="archive-selection"){
  const f=v.files;
  if(!f.chosen.size)throw Error("请先选择文件或目录");
  const p=await api("archive-points/"+encodeURIComponent(f.copy)+"/selection","POST",{Target:f.dest,Paths:[...f.chosen]});
  if(!valid())return;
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
  html=archiveFilesHTML(f);
 }else if(["archive-files","archive-dir","archive-up","archive-root","archive-find","archive-filepage"].includes(op)){
  const f=op==="archive-files"?{copy:id,dest:$("#archiveDest").value,chosen:new Set(),dir:"",query:""}:{...v.files};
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
  const p=await api("archive-points/"+encodeURIComponent(id)+"/preview","POST",{Target:$("#archiveDest").value});
  if(!valid())return;
  v.plan=p;html=archivePreviewHTML(p);
 }else if(op==="archive-apply"||op==="archive-cancel"){
  const apply=op==="archive-apply";
  v.writing=true;
  try{
   if(apply)await api("archive-points/"+encodeURIComponent(v.plan.Copy)+"/apply","POST",{Token:v.plan.Token});
   else await api("archive-restores/"+encodeURIComponent(id)+"/cancel","POST",{});
  }finally{v.writing=false}
  if(!valid())return;
  $("#detail").innerHTML="<p>"+(apply?"副本恢复已入队":"已取消排队")+"</p>"+button("archive-history","查看记录");
  return archiveCommand("archive-history",apply?"":v.cursor);
 }else{
  if(op==="archive-search")v.q=$("#archiveFind").value.trim();
  const q=new URLSearchParams();
  if(v.q)q.set("q",v.q);
  const cursor=op==="archive-next"?id:"";
  if(cursor)q.set("before",cursor);
  const points=await api("archive-points"+(q.toString()?"?"+q:""));
  if(!valid())return;
  html=archiveListHTML(points,v.q,cursor);
 }
 if(opening)show("异地副本隔离恢复",html);
 else {
  const scroll=op==="archive-pick"?$("#archiveRestore .scroll")?.scrollTop:0;
  $("#detail").innerHTML=html;
  if(scroll)$("#archiveRestore .scroll").scrollTop=scroll;
  if(!["archive-pick","archive-remove","archive-history"].includes(op))dialog.scrollTop=0;
 }
 if(watch)v.timer=setTimeout(()=>{
  if(current()&&dialog.open)archiveCommand("archive-history",id).catch(e=>{
   if(v===archiveView&&v.seq===seq+1&&dialog.open)$("#dialogError").textContent=e.message;
  });
 },3000);
}

function archiveScopeHTML(scope){
 if(!scope)return "<p>恢复范围 · 整个版本</p>";
 return "<p>选中 "+scope.Paths.length+" 个路径 · 含父目录共 "+scope.Entries+" 项 · 普通文件 "+scope.Files+" 个 · "+size(scope.Bytes)+"</p>"+
  selectionSummary(scope.Paths)+'<p class="hint">只校验所读分卷和恢复文件。整份副本完整性请通过副本复核确认。</p>';
}

function archiveFilesHTML(f){
 const rows=f.page.Items.map((x,i)=>[
  x.Kind==="link"?"链接":button("archive-pick",f.chosen.has(x.Path)?"已选 · 移除":"选择",String(i),f.chosen.has(x.Path)?"primary":""),
  esc(f.query?x.Path:x.Path.split("/").at(-1))+(x.Kind==="dir"?button("archive-dir","打开",String(i)):""),
  x.Kind==="dir"?"目录":x.Kind==="link"?"链接":size(x.Bytes),new Date(x.Modified).toLocaleString("zh-CN")
 ]);
 const picked=[...f.chosen].map((path,i)=>"<li>"+esc(path)+button("archive-remove","移除",String(i))+"</li>").join("");
 return '<section id="archiveRestore"><h3>副本文件 · 隔离目标 '+esc(f.dest)+'</h3>'+
  '<div class="file-tools"><input type="search" aria-label="在副本中搜索路径" id="archiveFileQuery" value="'+esc(f.query)+'" placeholder="在整个副本中搜索路径">'+button("archive-find","搜索")+button("archive-root","根目录")+(f.dir?button("archive-up","上级目录"):"")+"</div>"+
  (f.page.Hidden?'<p class="alert">有 '+f.page.Hidden+" 个非 UTF-8 路径无法显示，选择父目录会包含这些条目。</p>":"")+
  table(f.query?"搜索结果":"/"+f.dir,["选择","名称","类型或大小","修改时间"],rows,"没有匹配的条目")+
  '<div class="pager">'+(f.offset?button("archive-filepage","上一页",String(f.offset-100)):"")+"第 "+(f.offset/100+1)+" 页"+(f.page.Next?button("archive-filepage","下一页",String(f.page.Next)):"")+"</div>"+
  '<p class="hint">可跨页选择。选中目录会包括其全部内容，系统也会恢复所需的父目录。</p>'+
  (picked?'<ol class="selected-paths">'+picked+"</ol>":"")+
  '<div class="pager">'+button("archive-first","返回副本列表")+(picked?button("archive-clear","清空选择"):"")+button("archive-selection","预览所选 · "+f.chosen.size,"","primary")+"</div></section>";
}

function archiveReportHTML({Run:r,Scope:s,Result:x},before){
 return '<section id="archiveRestore"><h3>恢复详情 · '+esc(r.name)+"</h3><p>"+esc(r.pool)+" · "+esc(r.origin)+" → "+esc(r.destination)+" / archive-"+esc(r.id)+"</p>"+
  '<p>'+when(r.created)+" 至 "+when(r.ended)+" · "+badge(r.state)+" "+progress(r)+"</p>"+archiveScopeHTML(s)+
  (x?"<p>已恢复 "+esc(r.restored)+" 项 · 读回通过 "+x.VerifiedFiles+" 个文件 · "+size(x.VerifiedBytes)+" · 提示 "+esc(r.warnings)+" 条</p>"+
   (x.Notes.length?'<details open><summary>提示明细，最多 100 条</summary><ol>'+x.Notes.map(n=>"<li>"+esc(n)+"</li>").join("")+"</ol></details>":""):'<p class="hint">此记录没有读回统计。</p>')+
  '<div class="pager">'+button("archive-history","返回记录",before)+button("archive-report","刷新详情",r.id)+button("archive-export","导出 JSON")+"</div></section>";
}
