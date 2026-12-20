"use strict";

let backfillView=null;
function stopBackfill(){
 if(backfillView)clearTimeout(backfillView.timer);
 backfillView=null;
}
const backfillStates={missing:"缺少记录",blocked:"主版本不可补",mismatch:"记录差异",unverified:"未核验",waiting:"等待计划",abandoned:"已放弃",expired:"已清理",retiring:"清理中",succeeded:"读回通过"};
const backfillState=s=>esc(backfillStates[s]||labels[s]||s);
const backfillMode=mode=>mode==="waiting"?"等待计划":"立即入队";
const backfillHead=v=>'<section id="backfill"><h3>'+esc(v.Name)+" → "+esc(v.Target)+"</h3>"+
 (v.Blocked?'<p class="alert">'+esc(v.Blocked)+"，当前仅供查看。</p>":"");

function coverageHTML(v,missing,selected=[]){
 const c=v.Counts,canPick=!v.Blocked&&v.Items.some(r=>r.state==="missing");
 const rows=v.Items.map((r,i)=>[
  !v.Blocked&&r.state==="missing"?'<label><input type="checkbox" id="gap'+i+'"'+(selected.includes(r.origin)?" checked":"")+'>补复制</label>':"—",
  when(r.time)+"<small>"+esc(r.origin)+"</small>",size(r.bytes),backfillState(r.state),when(r.checked)
 ]);
 return backfillHead(v)+'<p class="summary">主池保留 '+(c.total||0)+" 份 · 读回通过 "+(c.succeeded||0)+" · 缺少记录 "+(c.missing||0)+" · 失败 "+(c.failed||0)+" · 记录差异 "+(c.mismatch||0)+"</p>"+
  '<div class="pager">'+button("backfill-list","全部版本","",missing?"":"primary")+button("backfill-missing","仅看缺失","",missing?"primary":"")+button("backfill-history","补复制批次")+"</div>"+
  table("历史覆盖",["选择","数据时间 / 源版本","逻辑大小","目标状态","上次读回"],rows,"当前范围没有版本")+
  '<p class="hint">按主池登记顺序倒序显示。覆盖情况来自控制库，远端内容请通过副本复核确认。每次只提交本页选择，翻页会清空选择。</p>'+
  (canPick&&v.Cron?'<label><input type="checkbox" id="backfillNow">立即入队，跳过下次计划 '+when(v.Due)+"</label>":"")+
  '<div class="pager">'+(v.Next?button("backfill-next","更早版本",v.Next):"")+
  (canPick?button("backfill-all","切换本页全选")+button("backfill-preview","预览补复制","","primary"):"")+"</div></section>";
}

function backfillPreviewHTML(p){
 return backfillHead(p)+'<p class="summary">'+p.Items.length+" 份 · 逻辑总量 "+size(p.Bytes)+" · "+backfillMode(p.Mode)+(p.Mode==="waiting"?" "+when(p.Due)+" · "+esc(p.Zone):"")+"</p>"+
  table("核对源版本",["数据时间","源版本","逻辑大小"],p.Items.map(x=>[when(x.Time),esc(x.Origin),size(x.Bytes)]))+
  '<p class="hint">请核对目标空间与保留策略。入队后主版本受清理保护，目标逐文件读回成功后才发布。预览有效至 '+when(p.Expires)+"。</p>"+
  '<div class="pager">'+button("backfill-back","返回选择")+button("backfill-apply","确认补复制","","primary")+"</div></section>";
}

function backfillHistoryHTML(v,rows,before){
 return backfillHead(v)+table("补复制批次",["批次","创建时间 / 操作人","提交方式","曾发布 / 总数","当前失败","操作"],rows.map(r=>[
  "#"+esc(r.id),when(r.created)+"<small>"+esc(r.actor)+"</small>",backfillMode(r.mode),esc(r.published)+" / "+esc(r.total),esc(r.failed),button("backfill-detail","批次进度",r.id)
 ]),"暂无补复制批次")+'<div class="pager">'+button("backfill-list","返回覆盖清单")+(before?button("backfill-history","最新批次"):"")+
 (rows.length===30?button("backfill-history","更早批次",rows.at(-1).id):"")+"</div></section>";
}

function backfillStatusHTML(v){
 const total=v.Items.length;
 return backfillHead(v)+'<p class="summary">批次 #'+esc(v.ID)+" · "+esc(v.Actor)+" · "+when(v.Created)+" · "+backfillMode(v.Mode)+"</p>"+
  '<progress aria-label="首次发布进度" max="'+total+'" value="'+v.Published+'"></progress>'+
  '<p>曾发布 '+v.Published+" / "+total+" · 当前读回通过 "+v.Passed+" · 等待或运行 "+v.Pending+" · 失败 "+v.Failed+"</p>"+
  table("逐版本进度",["源版本 / 数据时间","大小","当前状态","阶段 / 尝试","首次发布"],v.Items.map(x=>[
   esc(x.origin)+"<small>"+when(x.time)+"</small>",size(x.bytes),backfillState(x.state),progress(x)+"<small>"+esc(x.attempts)+" 次</small>",when(x.published)
  ]))+
  '<p class="hint">首次发布进度保留历史结果。后续复核失败或清理会改变当前状态。'+(v.Pending&&!v.Blocked?"每 3 秒刷新。":"")+"</p>"+
  '<div class="pager">'+button("backfill-history","返回批次")+button("backfill-detail","刷新进度",v.ID)+
  (v.Token?button("backfill-retry","立即重试首次复制失败项 · "+v.Retryable,"","primary"):"")+"</div></section>";
}

async function backfillCommand(op,id=""){
 if(page!=="copies"||data?.me.Role!=="admin")return;
 const opening=op==="backfill-open";
 if(opening){
  stopBackfill();
  backfillView={id,csrf:data.me.CSRF,seq:0,missing:false};
  op="backfill-list";
 }
 const v=backfillView;
 if(!v||v.writing||(!opening&&!dialog.open))return;
 const current=()=>v===backfillView&&v.csrf===data?.me.CSRF&&data?.me.Role==="admin"&&page==="copies";
 if(op==="backfill-all"){
  const boxes=v.list.Items.map((r,i)=>r.state==="missing"?$("#gap"+i):null).filter(Boolean);
  const select=boxes.some(x=>!x.checked);
  for(const box of boxes)box.checked=select;
  return;
 }
 const base="replicas/"+encodeURIComponent(v.id)+"/";
 const writing=op==="backfill-apply"||op==="backfill-retry";
 if(writing){
  const retry=op==="backfill-retry",p=retry?v.status:v.preview;
  if(!p?.Token||!confirm(retry?"立即重试批次 #"+p.ID+" 的 "+p.Retryable+" 份失败记录？":"确认向 "+p.Target+" 补复制 "+p.Items.length+" 份历史版本？\n"+backfillMode(p.Mode)+" · "+size(p.Bytes)))return;
 }
 const seq=++v.seq;
 const valid=()=>current()&&seq===v.seq&&Boolean(dialog.open)!==opening;
 clearTimeout(v.timer);
 $("#dialogError").textContent="";
 let html;
 if(["backfill-list","backfill-missing","backfill-next"].includes(op)){
  const missing=op==="backfill-next"?v.missing:op==="backfill-missing";
  const q=new URLSearchParams();
  if(missing)q.set("filter","missing");
  if(op==="backfill-next")q.set("before",id);
  const list=await api(base+"coverage"+(q.toString()?"?"+q:""));
  if(!valid())return;
  v.list=list;v.missing=missing;v.selected=[];
  html=coverageHTML(list,missing);
 }else if(op==="backfill-preview"){
  const Origins=v.list.Items.flatMap((r,i)=>r.state==="missing"&&$("#gap"+i).checked?[r.origin]:[]);
  if(!Origins.length)throw Error("请先选择缺失版本");
  const Immediate=Boolean(v.list.Cron&&$("#backfillNow").checked);
  const preview=await api(base+"backfills/preview","POST",{Origins,Immediate});
  if(!valid())return;
  v.selected=Origins;v.preview=preview;
  html=backfillPreviewHTML(preview);
 }else if(op==="backfill-back"){
  html=coverageHTML(v.list,v.missing,v.selected);
 }else if(op==="backfill-history"){
  const rows=await api(base+"backfills"+(id?"?before="+encodeURIComponent(id):""));
  if(!valid())return;
  html=backfillHistoryHTML(v.list,rows,id);
 }else if(writing){
  const retry=op==="backfill-retry";
  v.writing=true;
  let result;
  try{
   result=await api(retry?"backfills/"+v.status.ID+"/retry":base+"backfills/apply","POST",{Token:retry?v.status.Token:v.preview.Token});
  }finally{v.writing=false}
  if(!valid())return;
  const batch=retry?v.status.ID:result.id;
  $("#detail").innerHTML='<p>批次 #'+esc(batch)+' 已提交。</p>'+button("backfill-detail","查看进度",batch)+button("backfill-history","返回批次");
  await refresh();
  if(valid())await backfillCommand("backfill-detail",batch);
  return;
 }else if(op==="backfill-detail"){
  const status=await api("backfills/"+encodeURIComponent(id));
  if(!valid())return;
  v.status=status;html=backfillStatusHTML(status);
  if(status.Pending&&!status.Blocked)v.timer=setTimeout(()=>{
   if(valid())backfillCommand("backfill-detail",id).catch(e=>{
    if(current()&&dialog.open&&v.seq===seq+1)$("#dialogError").textContent=e.message;
   });
  },3000);
 }else return;
 if(opening)show("历史覆盖与补复制",html);
 else $("#detail").innerHTML=html;
 if(op!=="backfill-detail")dialog.scrollTop=0;
}
