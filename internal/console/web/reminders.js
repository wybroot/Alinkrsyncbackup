"use strict";

const noticeEvents={maintenance:"维护预告",raised:"告警",resolved:"恢复",test:"测试",reminder:"无人认领提醒",escalated:"持续故障升级"};

function reminderSummary(v){
 if(!v)return "";
 const p=v.Policy;
 const rules=[];
 if(p.UnclaimedMinutes)rules.push("无人认领 "+esc(p.UnclaimedMinutes)+" 分钟后提醒");
 if(p.EscalateMinutes)rules.push("持续 "+esc(p.EscalateMinutes)+" 分钟后升级");
 if(rules.length){
  rules.push(p.RepeatMinutes?"每 "+esc(p.RepeatMinutes)+" 分钟重复":"各阶段仅通知一次");
  if(p.QuietStart)rules.push("静默 "+esc(p.QuietStart)+"–"+esc(p.QuietEnd)+" "+esc(p.Zone));
 }else rules.push("后续提醒与升级已关闭");
 return '<article class="panel"><div class="title"><h2>告警升级与提醒</h2>'+
  button("reminders-edit","设置提醒策略")+'</div><p class="reminderSummary">'+
  (rules.length>1&&v.Quiet?'<span class="tag">当前静默</span> ':"")+rules.join(" · ")+'</p></article>';
}

function reminderForm(p){
 const minutes=(name,label)=>`<label>${label}（分钟）<input name="${name}" type="number" min="0" max="43200" value="${esc(p[name])}" required></label>`;
 return `<form id="reminderForm">
 <p>全局策略沿用任务的邮件和 Webhook 渠道。仅站内的任务不会外发提醒。</p>
 ${minutes("UnclaimedMinutes","无人认领提醒")}
 ${minutes("EscalateMinutes","持续未解除升级")}
 ${minutes("RepeatMinutes","重复间隔")}
 <p class="hint">前两项从告警发生时起算，填 0 关闭对应阶段。认领后仍可升级。重复间隔为 0 时每个阶段只发送一次。</p>
 <div class="rules">
 <label>静默开始<input type="time" name="QuietStart" value="${esc(p.QuietStart)}"></label>
 <label>静默结束<input type="time" name="QuietEnd" value="${esc(p.QuietEnd)}"></label></div>
 <label>时区<input name="Zone" required maxlength="64" value="${esc(p.Zone)}" placeholder="Asia/Shanghai"></label>
 <p class="hint">静默时段可跨午夜，两项留空表示全天可提醒。首次告警、恢复通知和渠道测试照常发送。保存会立即重新检查已有告警。</p>
 <button class="primary">保存提醒策略</button></form>`;
}

function reminderValues(fields){
 const p={};
 for(const k of ["UnclaimedMinutes","EscalateMinutes","RepeatMinutes"]){
  p[k]=Number(fields[k].value);
  if(!Number.isInteger(p[k])||p[k]<0||p[k]>43200)throw Error("请填写 0 至 43200 之间的整数");
 }
 if(p.UnclaimedMinutes&&p.EscalateMinutes&&p.UnclaimedMinutes>=p.EscalateMinutes)throw Error("升级时限应大于无人认领提醒时限");
 if(p.RepeatMinutes&&!p.UnclaimedMinutes&&!p.EscalateMinutes)throw Error("请先开启提醒或升级");
 for(const k of ["QuietStart","QuietEnd","Zone"])p[k]=fields[k].value.trim();
 if((p.QuietStart||p.QuietEnd)&&(!p.QuietStart||!p.QuietEnd||p.QuietStart===p.QuietEnd))throw Error("请填写两个不同的静默时间，或全部留空");
 return p;
}

function reminderEditor(){
 const v=data.reminders;
 show("告警升级与提醒",reminderForm(v.Policy));
 const form=$("#reminderForm"),submit=form.querySelector("button");
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  submit.disabled=true;
  try{
   const Reminders=reminderValues(form.elements);
   await api("reminders","PUT",{Token:v.Token,Reminders});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("提醒策略已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}

function noticeDetail(o,v){
 const muted=v?.Quiet&&["reminder","escalated"].includes(o.event);
 return esc(o.detail)+(o.state==="queued"?(muted?"<small>静默中，结束后重新检查</small>":o.due!=="0"?"<small>下次尝试 "+when(o.due)+"</small>":""):"");
}

function noticeAttemptsHTML({notice:o,attempts},op="notice-detail"){
 const more=Number(o.attempts)>attempts.length?"仅展示最近 50 次有明细的投递。升级前的尝试可能只有计数。":"";
 return "<p>"+esc(o.route)+" · "+esc(o.job)+" · "+esc(noticeEvents[o.event]||o.event)+" · "+badge(o.state)+"</p>"+
  "<p>消息编号 "+esc(o.id)+" · 已尝试 "+esc(o.attempts)+" 次 "+button(op,"刷新记录",o.id)+"</p>"+
  table("投递尝试",["次数","开始","结束","状态","渠道回执","计划重试"],attempts.map(a=>[
   esc(a.attempt),when(a.started),when(a.ended),badge(a.state),esc(a.detail)||"—",when(a.due)
  ]),"暂无投递明细")+'<p class="hint">'+more+"渠道接受消息后，仍需在接收端确认实际送达。服务中断时，未取得回执的尝试可能已送达。</p>";
}
async function openNoticeDetail(id){
 if(page!=="notices"||data?.me.Role!=="admin")return;
 const session=data.me.CSRF;
 show("通知投递详情",'<p role="status">正在读取投递记录…</p>');
 const loading=$("#detail").firstElementChild;
 const current=()=>dialog.open&&page==="notices"&&data?.me.CSRF===session&&$("#detail").firstElementChild===loading;
 try{
  const detail=await api("notices/"+encodeURIComponent(id));
  if(current())$("#detail").innerHTML=noticeAttemptsHTML(detail);
 }catch(e){
  if(current())$("#detail").innerHTML='<p role="alert">'+esc(e.message)+"</p>"+button("notice-detail","重新读取",id);
 }
}

let noticeState="",noticeCursors=[""];
const noticeRanges={"":"失败优先",failed:"待处理失败",pending:"待投递与投递中",all:"全部历史"};
function resetNoticeHistory(state=""){
 noticeState=state;noticeCursors=[""];
}
function noticeFilters(){
 return '<div class="pager">'+Object.entries(noticeRanges).map(([id,label])=>id===noticeState?"<b>"+label+"</b>":button("notice-range",label,id)).join(" ")+
  (noticeState==="failed"?button("page","返回风险中心","risks"):"")+"</div>";
}
function noticePager(){
 if(!noticeState)return '<p class="hint">最多显示 200 条，选择「全部历史」可翻页。</p>';
 return '<div class="pager">'+(noticeCursors.length>1?button("notice-prev","上一页"):"")+" 第 "+noticeCursors.length+" 页 · 本页 "+data.outbox.length+" 条 "+(data.nextNotice?button("notice-next","下一页"):"")+"</div>";
}
async function noticeHistoryCommand(op,id){
 if(page!=="notices"||data?.me.Role!=="admin")return;
 if(op==="notice-range")resetNoticeHistory(id);
 if(op==="notice-prev"&&noticeCursors.length>1)noticeCursors.pop();
 if(op==="notice-next"&&data.nextNotice)noticeCursors.push(data.nextNotice);
 await refreshHistory();
}
