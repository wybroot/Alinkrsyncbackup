"use strict";

function eventPage(data,pageNumber){
 const rows=(data.events||[]).map(e=>[
  when(e.at),esc(e.name)+"<small>"+esc(e.actor)+"</small>",badge(e.state),
  esc(e.message)+"<small>"+esc(e.run)+"</small>",button("log","查看运行",e.run)
 ]);
 return table("备份运行事件 · 第 "+pageNumber+" 页",["时间","任务 / 触发者","当前状态","事件 / 运行 ID","详情"],rows,"没有符合条件的备份事件")+
  '<div class="pager">'+(pageNumber>1?button("prevEvents","上一页"):"")+"<span>本页 "+rows.length+" 条</span>"+
  (data.nextEvent?button("nextEvents","下一页"):"")+"</div>";
}

function volumeChart(ops,key,name){
 const first=Math.floor(ops.at/3600)-167;
 const used=[];
 let bars="",last=0;
 for(const row of ops.trend){
  const at=Number(row.at),hour=Math.floor(at/3600)-first;
  if(!Number.isSafeInteger(at)||at<=0||at>ops.at)continue;
  const capacity=row[key+"Total"],available=row[key+"Free"];
  if(hour<0||hour>167||!/^\d{1,20}$/.test(capacity)||!/^\d{1,20}$/.test(available))continue;
  const total=BigInt(capacity),free=BigInt(available);
  if(total===0n||total>0xffffffffffffffffn||free>total)continue;
  last=Math.max(last,at);
  // Keep uint64 samples exact and truncate tenths so labels never round up to a warning or stop threshold.
  const percent=Number(1000n*(total-free)/total)/10;
  used.push(percent);
  const detail=when(row.at)+" · 已用 "+percent.toFixed(1)+"% · 剩余 "+size(free);
  const height=Math.max(percent,0.7);
  bars+='<rect x="'+(hour*4)+'" y="'+(100-height)+'" width="3.6" height="'+height+'" class="'+
    (percent>=95?"critical":percent>=80?"warning":"normal")+'"><title>'+esc(detail)+'</title></rect>';
 }
 const summary=used.length?used.length+" 个采样点 · 最高使用率 "+Math.max(...used).toFixed(1)+"%":"暂无有效采样";
 const recent=last?'<small>最近有效采样 '+when(last)+(ops.at-last>7200?" · 已超过 2 小时":"")+'</small>':"";
 return '<section class="volumeChart"><strong>'+name+'</strong><small>'+summary+'</small>'+recent+
  '<svg viewBox="0 -3 672 106" role="img" aria-label="'+name+'近七天空间使用率，'+summary+'">'+
  '<path d="M0 100H672 M0 50H672 M0 0H672"/>'+bars+
  '<path class="limits" d="M0 20H672 M0 5H672"/></svg>'+
  '<div><span>7 天前</span><span>本小时</span></div></section>';
}

function operationsPage(data){
 const o=data.operations;
 const counts=new Map(o.runs.map(r=>[r.state,Number(r.count)]));
 const count=state=>counts.get(state)||0;
 const good=count("succeeded"),bad=count("failed"),total=good+bad;
 const pending=data.replicas.reduce((sum,r)=>sum+Number(r.pending),0);
 const failures=new Map(o.failedCopies.map(r=>[r.job,Number(r.count)]));
 const completed=new Map(o.completed.map(r=>[r.job,r]));
 const problems=new Map();
 for(const a of data.alarms){
  if(!problems.has(a.job))problems.set(a.job,new Set());
  problems.get(a.job).add(a.message);
 }
 const lagging=new Set(data.replicas.filter(r=>r.oldest&&o.at-Number(r.oldest)>86400).map(r=>r.job));
 const health=data.jobs.map(j=>{
  const final=completed.get(j.id);
  const reasons=problems.get(j.id)||new Set();
  if(!j.latest)reasons.add("暂无可用版本");
  if(final?.state==="failed")reasons.add("最近完成的备份失败");
  if(failures.has(j.id))reasons.add(failures.get(j.id)+" 份副本失败");
  if(lagging.has(j.id))reasons.add("副本积压超过 24 小时");
  const paused=j.due==="0";
  const title=reasons.size?"需处理":paused?"已停用":final?.state==="canceled"?"最近已取消":"有可用版本";
  return {priority:reasons.size?0:paused?2:1, cells:[
   esc(j.name)+"<small>"+esc(j.host)+(paused?" · 定时停用":"")+"</small>",
   '<span class="tag '+(reasons.size?"failed":paused||final?.state==="canceled"?"":"ready")+'">'+title+'</span>'+
    [...reasons].map(text=>"<small>"+esc(text)+"</small>").join(""),
   badge(j.lastState)+"<small>上次结束 "+when(final?.ended)+"</small>",when(j.latest),
   button("eventJob","日志",j.id)+button("history","版本",j.id)
  ]};
 }).sort((a,b)=>a.priority-b.priority);
 const stats=[
  ["24 小时成功率",total?(100*good/total).toFixed(1)+"%":"—",good+" 成功 · "+bad+" 失败"],
  ["正在备份",count("running")+count("canceling"),count("queued")+" 排队 · "+count("canceled")+" 已取消（24 小时）"],
  ["需处理的任务",health.filter(h=>!h.priority).length,"共 "+health.length+" 个任务"],
  ["待同步副本",pending,[...failures.values()].reduce((a,b)=>a+b,0)+" 份失败"]
 ];
 const cards='<div class="stats">'+stats.map(([label,value,detail])=>'<article><small>'+label+'</small><strong>'+value+'</strong><small>'+detail+'</small></article>').join("")+'</div>';
 const config=o.config, control=o.controlBackup?.[0];
 const controlIssue=data.alarms.some(a=>a.job==="@system"&&a.kind==="control");
 const status=controlIssue?'<span class="tag failed">控制备份异常</span>':!config?.control?"未配置":!control?"待首次备份":control.checked?"复核通过":"待复核";
 const settings=config?table("系统配置 · 只读",["程序 / 启动时间","来源 / 副本目标","恢复目标 / 通知渠道","控制库自动备份"],[[
  esc(config.version)+"<small>"+when(o.started)+"</small>",config.sources+" / "+config.targets,config.destinations+" / "+config.channels,
  status+"<small>最近完成 "+when(control?.at)+"</small><small>最近复核通过 "+when(control?.checked)+"</small>"
 ]]):"";
 return cards+'<p class="hint">按结束时间统计近 24 小时，成功率仅计算成功和失败的主备份。副本失败计入待同步。</p>'+
  data.alarms.filter(a=>a.job==="@system"&&a.kind!=="capacity").map(a=>'<p class="alert">'+esc(a.message)+'</p>').join("")+
  table("任务健康检查",["任务 / 来源","检查结果","最近运行","可用版本数据时间","排查"],health.map(h=>h.cells),"暂无备份计划")+
  (o.sampleError?'<p class="alert">容量采样写入失败，请检查控制库。</p>':"")+
  '<article class="panel"><div class="title"><h2>空间使用率 · 近 7 天</h2></div><div class="volumeGrid">'+
  volumeChart(o,"pool","默认主池")+Object.entries(o.primaryTrends||{}).map(([name,trend])=>volumeChart({at:o.at,trend},"pool","主池 "+esc(name))).join("")+volumeChart(o,"control","控制目录")+
  '</div><p class="hint">每小时采样一次，空白表示没有数据。虚线标出 80% 预警线和 95% 停写线。悬停柱形查看采样时间及剩余空间。</p></article>'+
  capacityTable(data.capacity,data.primaryCapacity)+settings;
}
