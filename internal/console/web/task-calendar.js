"use strict";

let taskCalendarView=null,taskCalendarRequest=0;
const taskTypes={backup:"主备份",copy:"定时复制",inspect:"完整性校验",drill:"恢复演练"};
const taskHour=s=>new Date(s.Start*1000).getHours();

function taskCalendarHTML({report:v,hour,filter,index}){
 const events=v.Entries;
 const bins=Array.from({length:24},()=>({total:0,risk:0}));
 for(const s of events){
  const bin=bins[taskHour(s)];
  bin.total++;
  if(s.Conflict)bin.risk++;
 }
 const peak=Math.max(1,...bins.map(b=>b.total));
 const chart=bins.map(({total,risk},i)=>{
  const h=String(i).padStart(2,"0"),text=h+" 时 · "+total+" 项 · "+risk+" 项可能排队";
  return `<button data-do="task-hour" data-id="${i}" title="${text}" aria-label="${text}" aria-pressed="${hour===i}" class="${risk?"busy":""}">
   <b>${total}</b><meter min="0" max="${peak}" value="${total}" aria-hidden="true"></meter>${h}</button>`;
 }).join("");
 const selected=events.filter(s=>hour===null||taskHour(s)===hour);
 const options=[["all","全部",()=>true],["conflict","可能排队",s=>s.Conflict],["maintenance","维护暂停",s=>s.Maintenance],
  ...Object.entries(taskTypes).map(([id,label])=>[id,label,s=>s.Kind===id])];
 const filters=options.map(([id,label,fn])=>button("task-filter",label+" · "+selected.filter(fn).length,id,id===filter?"primary":"")).join("");
 const visible=selected.filter(options.find(x=>x[0]===filter)[2]);
 const size=30,last=Math.max(0,Math.ceil(visible.length/size)-1);
 const rows=visible.slice(index*size,index*size+size).map(s=>[
  when(s.Start),esc(s.Task)+"<small>"+(s.Target?"目标池 · "+esc(s.Target):"主池")+"</small>",
  taskTypes[s.Kind]+(s.Origin?"<small>版本 "+esc(s.Origin)+"</small>":""),
  esc(s.Seconds)+" 秒<small>"+(s.Samples?"近 "+esc(s.Samples)+" 次均值":"默认估算")+"</small>",
  s.Maintenance?'<span class="tag">维护暂停</span><small>'+esc(s.Maintenance)+"</small>":
   s.Conflict?'<span class="tag risk-warning">'+esc(s.Conflict)+'</span><small>与 '+esc(s.Peer)+" 重叠</small>":"—",
  (s.Kind==="backup"||s.Kind==="copy")&&s.Job?button("task-stagger","错峰建议",String(events.indexOf(s))):"—"
 ]);
 const ranges=[1,7,30].map(n=>button("task-calendar",n+" 天",String(n),v.Days===n?"primary":"")).join("");
 const pager=last?'<div class="pager">'+(index?button("task-page","上一页",String(index-1)):"")+"第 "+(index+1)+" / "+(last+1)+" 页"+(index<last?button("task-page","下一页",String(index+1)):"")+"</div>":"";
 const immediate=v.OnPublish.length?'<details><summary>发布后立即复制 · '+v.OnPublish.length+" 项，触发时间待定</summary>"+
  table("不计入定时冲突",["备份任务","目标池"],v.OnPublish.map(s=>[esc(s.Task),esc(s.Target)]))+"</details>":"";
 return '<section id="taskCalendar"><div class="pager">'+ranges+'</div>'+
  '<p>'+when(v.At)+" 至 "+when(v.Until)+" · 传输并发 "+esc(v.Concurrency)+" · "+events.length+" 次计划触发</p>"+
  (v.Truncated?'<p class="alert">只分析最早的 5000 次触发。请缩短查询范围。</p>':"")+
  '<h3>按本地小时汇总</h3><div class="taskHours">'+chart+'</div>'+
  '<p class="hint">橙色表示存在排队风险。点选小时筛选，再次点选可取消。'+(hour===null?"全部时段":"当前筛选 "+hour+" 时")+'</p>'+
  '<div class="taskFilters">'+filters+'</div>'+
  table("任务明细",["预计触发","任务 / 位置","类型","预计耗时","排队风险","计划调整"],rows,"该范围没有匹配的计划")+pager+immediate+
  '<p class="hint">时长取最近最多 10 次成功记录的均值。定时复制及缺少样本的任务按 60 秒估算。按预计时间重叠提示风险，未模拟实际排队和重试。维护暂停项单独列出。</p></section>';
}

function staggerHTML(p){
 const compare=[["当前",p.Before],...(p.Token?[["建议",p.After]]:[])].map(([label,s])=>[
  label,esc(s.Cron),when(s.Next),esc(s.Runs),esc(s.Conflicts),esc(s.Maintenance),esc(s.TotalConflicts)
 ]);
 const impact=p.Token?'<p>建议'+(p.Shift>0?"推迟":"提前")+" "+Math.abs(p.Shift)+" 分钟 · "+(p.Samples?"近 "+esc(p.Samples)+" 次成功记录的均值":"默认估算")+" "+esc(p.Seconds)+" 秒</p>":
  '<p class="hint">'+esc(p.Reason)+"</p>";
 return '<section id="taskCalendar"><h3>错峰建议 · '+esc(p.Task)+(p.Target?" → "+esc(p.Target):" · 主备份")+"</h3>"+
  '<p class="hint">按计划时区 '+esc(p.Zone)+" 计算，时间按浏览器时区显示。分析范围 "+when(p.At)+" 至 "+when(p.Until)+"。</p>"+
  table("未来 7 天预计情况",["方案","Cron","下次触发","触发次数","预计排队","维护暂停","全局排队"],compare)+impact+
  (p.Token?'<p class="hint">应用后将持续使用新计划。请核对备份时效和业务允许的时间。建议有效至 '+when(p.Expires)+"。</p>":"")+
  '<div class="pager">'+button("task-back","返回日历")+(p.Token?button("task-apply","确认应用建议","","primary"):"")+"</div></section>";
}

async function staggerCommand(op,id){
 const v=taskCalendarView;
 if(!v||!dialog.open)return;
 const seq=++taskCalendarRequest;
 $("#dialogError").textContent="";
 if(op==="task-stagger"){
  const s=v.report.Entries[Number(id)];
  const p=await api("jobs/"+encodeURIComponent(s.Job)+"/stagger/preview","POST",{Target:s.Target||""});
  if(seq!==taskCalendarRequest||!dialog.open||taskCalendarView!==v||page!=="jobs")return;
  v.preview=p;
  $("#detail").innerHTML=staggerHTML(p);
 }else if(op==="task-back"){
  delete v.preview;
  $("#detail").innerHTML=taskCalendarHTML(v);
 }else if(op==="task-apply"){
  const p=v.preview;
  if(!p?.Token||!confirm("确认修改「"+p.Task+"」"+(p.Target?"至 "+p.Target+" 的复制":"主备份")+"计划？\n"+p.Before.Cron+" → "+p.After.Cron+" · "+p.Zone))return;
  await api("jobs/"+encodeURIComponent(p.Job)+"/stagger/apply","POST",{Token:p.Token,Target:p.Target});
  if(seq!==taskCalendarRequest||taskCalendarView!==v)return;
  dialog.close();taskCalendarView=null;
  await refresh();toast("错峰计划已应用，可重新打开日历核对");
  return;
 }
 dialog.scrollTop=0;
}

async function taskCalendarCommand(op,id){
 if(data?.me.Role!=="admin"||page!=="jobs")return;
 if(["task-stagger","task-back","task-apply"].includes(op))return staggerCommand(op,id);
 if(op==="task-calendar"){
  const seq=++taskCalendarRequest,csrf=data.me.CSRF,open=dialog.open;
  const report=await api("task-calendar?days="+encodeURIComponent(id));
  if(seq!==taskCalendarRequest||page!=="jobs"||data?.me.Role!=="admin"||csrf!==data.me.CSRF||dialog.open!==open)return;
  taskCalendarView={report,hour:null,filter:"all",index:0};
  if(!open){show("任务日历与资源冲突",taskCalendarHTML(taskCalendarView));return}
 }else{
  const v=taskCalendarView;
  if(!v||!dialog.open)return;
  if(op==="task-hour"){v.hour=v.hour===Number(id)?null:Number(id);v.index=0}
  if(op==="task-filter"){v.filter=id;v.index=0}
  if(op==="task-page")v.index=Number(id);
 }
 if($("#taskCalendar")){
  $("#detail").innerHTML=taskCalendarHTML(taskCalendarView);
  dialog.scrollTop=0;
 }
}
