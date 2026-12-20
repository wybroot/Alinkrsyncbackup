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
  size(r.bytes),when(r.checked),r.busy==="1"?"已有恢复任务":button("archive-preview","预览恢复",r.id)
 ]);
 return '<section id="archiveRestore"><div class="file-tools"><input type="search" id="archiveFind" aria-label="查找副本" placeholder="任务名、存储池或版本 ID" value="'+esc(q)+'">'+button("archive-search","查找")+"</div>"+
  '<label>隔离恢复目标<select id="archiveDest">'+v.Destinations.map(d=>'<option value="'+esc(d)+'">'+esc(d)+"</option>").join("")+"</select></label>"+
  '<p class="hint">选择整个版本恢复到新目录。列表取自控制库，执行时重新验证归档和可用空间。</p>'+
  table("已读回通过的副本",["任务 / 副本池","数据时间 / 源版本","逻辑大小","上次读回","操作"],rows,"没有符合条件的副本")+
  '<div class="pager">'+button("archive-history","我的恢复记录")+(before?button("archive-first","回到首页"):"")+(v.Next?button("archive-next","更早副本",v.Next):"")+"</div></section>";
}
function archivePreviewHTML(p){
 return '<section id="archiveRestore"><h3>核对整版恢复</h3>'+
  table("来源副本",["任务 / 存储池","源版本 / 数据时间","逻辑大小","上次读回"],[[esc(p.Name)+"<small>"+esc(p.Pool)+"</small>",esc(p.Origin)+"<small>"+when(p.Time)+"</small>",size(p.Bytes),when(p.Checked)]])+
  '<p>隔离目标 · '+esc(p.Destination)+"<small>新目录 archive-"+esc(p.ID)+"</small></p>"+
  '<p class="hint">不覆盖已有目录。'+(p.Owners?"按配置尝试还原属主。":"未启用属主还原。")+"请核对目标容量。预览有效至 "+when(p.Expires)+"。</p>"+
  '<div class="pager">'+button("archive-first","返回副本列表")+button("archive-apply","确认整版恢复","","primary")+"</div></section>";
}
function archiveHistoryHTML(v,before){
 const rows=v.Items.map(r=>[
  when(r.created)+"<small>"+esc(r.name)+" · "+esc(r.pool)+"</small><small>"+esc(r.origin)+"</small>",
  esc(r.destination)+"<small>archive-"+esc(r.id)+"</small>",
  badge(r.state)+"<small>"+when(r.ended)+"</small>",progress(r)+"<small>已恢复 "+esc(r.restored)+" 项 · 提示 "+esc(r.warnings)+" 条</small>",
  r.state==="queued"?button("archive-cancel","取消排队",r.id):"—"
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
 if(op==="archive-apply"&&(!v.plan||!confirm("确认从 "+v.plan.Pool+" 恢复整个版本到 "+v.plan.Destination+" 的新目录？")))return;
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
 else $("#detail").innerHTML=html;
 if(watch)v.timer=setTimeout(()=>{
  if(current()&&dialog.open)archiveCommand("archive-history",id).catch(e=>{
   if(v===archiveView&&v.seq===seq+1&&dialog.open)$("#dialogError").textContent=e.message;
  });
 },3000);
}
