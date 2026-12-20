// Offline DOM fixture for the console. No external packages or listener required.
import fs from "node:fs";
import vm from "node:vm";
import assert from "node:assert/strict";
const nodes=new Map();
const element=selector=>{
 if(!nodes.has(selector))nodes.set(selector,{
  dataset:{},innerHTML:"",hidden:false,isConnected:true,options:[],elements:{Cron:{value:"0 2 * * *"},namedItem(k){return this[k]??={value:""}}},
  replaceChildren(){this.innerHTML="";this.firstChild=null},
  showModal(){this.open=true},close(){this.open=false},
  querySelector(name){return element(selector+" "+name)}
 });
 return nodes.get(selector);
};
let click;
const context=vm.createContext({
 document:{querySelector:element,addEventListener(event,fn){if(event==="click")click=fn}},
 URLSearchParams,AbortSignal,clearTimeout(){},setTimeout(){},
 FormData:class{ *[Symbol.iterator](){yield* Object.entries({Name:"合同",Host:"docs",Cron:"0 2 * * *",Zone:"Asia/Shanghai"})} },
});
const run=code=>vm.runInContext(code,context);
const index=fs.readFileSync(new URL("../internal/console/web/index.html",import.meta.url),"utf8");
const scripts=Array.from(index.matchAll(/<script defer src="\/([\w-]+\.js)"><\/script>/g),m=>m[1]);
assert.equal(scripts.at(-1),"app.js");
for(const file of scripts){
 const source=fs.readFileSync(new URL("../internal/console/web/"+file,import.meta.url),"utf8");
 run(source.replace(/\nrefresh\(\);\s*$/,"\n"));
}
run(`data={me:{Role:"admin"},hosts:[{id:"docs",name:"docs",type:"本机目录"}],jobs:[{id:"j1",host:"docs",name:"合同",due:"0"}],
 versions:[{id:"v1",job:"j1",status:"ready",name:"合同",bytes:"10",locked:"0",expires:"0"}],destinations:[{id:"test",type:"隔离目录",replace:"false"}],
 nextVersion:"210",runs:[{id:"r1",phase:"传输 100% · 10B",state:"running",job:"j1"}]};
 const calls=[];
 api=async(path,method,body)=>{
  calls.push({path,method,body});
  if(path.startsWith("replicas/r1/coverage"))return {Name:"合同",Target:"vault",Cron:"0 2 * * *",Counts:{total:2,missing:1},Items:[{origin:"v1",state:"missing",bytes:"10"},{origin:"v2",state:"succeeded",bytes:"20"}]};
  if(path==="replicas/r1/backfills/preview")return {Token:"ticket",Mode:"waiting",Name:"合同",Target:"vault",Bytes:10,Items:[{Origin:"v1",Bytes:10}]};
  if(path==="replicas/r1/backfills/apply")return {id:"11"};
  if(path==="backfills/11")return {ID:"11",Actor:"admin",Name:"合同",Target:"vault",Pending:0,Passed:0,Failed:1,Published:0,Token:"again",Retryable:1,Items:[{origin:"v1",state:"failed",phase:"目标离线",attempts:"1"}]};
  if(path==="replicas/r1/backfills")return [{id:"11",published:"0",total:"1",failed:"1",mode:"waiting"}];
  if(path==="jobs/j1/stagger/preview")return {Job:"j1",Task:"月末备份",Target:"",Token:"ok",Zone:"UTC",Shift:10,Seconds:240,Before:{Cron:"0 1 * * *",Next:100,Conflicts:7},After:{Cron:"10 1 * * *",Next:700,Conflicts:0}};
  if(path==="stagger-batches/preview")return {Token:"batch",Changed:1,Items:[{Job:"j1",Task:"月末备份",Zone:"UTC",Shift:10,Before:{Cron:"0 1 * * *",TotalConflicts:2},After:{Cron:"10 1 * * *",TotalConflicts:0}}]};
  if(path==="stagger-batches/apply")return {id:"1"};
  if(path==="stagger-batches")return [{id:"1",changed:"1",actor:"admin",applied:"100",restored:"0"}];
  if(path==="stagger-batches/1")return {ID:"1",Actor:"admin",Applied:100,From:90,Until:110,Restored:0,Batch:{Changed:1,Items:[]},Outcomes:[]};
  if(path.startsWith("task-calendar?"))return {Days:Number(path.split("=")[1]),At:100,Until:400,Entries:[{Job:"j1",Start:120,Task:"月末备份",Samples:2,Seconds:240,Kind:"backup",Conflict:"主队列重叠",Peer:"财务核对"},{Job:"j1",Target:"vault",Task:"月末备份",Kind:"copy",Start:130}],OnPublish:[],Concurrency:2};
  if(path.startsWith("maintenance-calendar?days="))return {Days:Number(path.split("=")[1]),At:100,Entries:[]};
  if(path==="diagnostics/9")return [{name:"rsync",group:"system",state:"ok",previous:"failed",message:"执行成功",checked:"1234"}];
  if(path==="incidents/7")return {Incident:{id:"7",name:"合同",kind:"backup",status:"claimed",ack:"admin",elapsed:"8",revision:"17"},Events:[]};
  if(path==="jobs/j1/lifecycle")return {Token:"reviewed",Config:{Name:"合同",Enabled:true,Freshness:{MaxHours:0,GraceMinutes:120}}};
  if(path==="jobs/preview")return {times:["08:00","09:00","10:00"],capacity:{Pool:{Free:100},Control:{}},repo:"demo"};
  return data;
 };
 render()`);
const body=()=>element("#body").innerHTML;
const press=(op,id="")=>click({target:{closest(){return {dataset:{do:op,id}}}}});
assert.match(body(),/等待最终结果/);
run(`data.health={Active:1,Unacked:3,Risks:[{area:"backup",level:"critical",job:"j1",name:"合同",message:"未通过"}]};render()`);
await press("page","jobs");
await press("task-calendar","7");
assert.match(element("#detail").innerHTML,/财务核对/);
await press("task-filter","conflict");
assert.match(element("#detail").innerHTML,/月末备份/);
await press("task-stagger","0");
assert.match(element("#detail").innerHTML,/推迟 10 分钟/);
run("globalThis.confirm=()=>false");
await press("task-apply");
assert.equal(run('calls.some(c=>c.path==="jobs/j1/stagger/apply")'),false);
await press("task-back");
await press("task-calendar","1");
assert.equal(run('calls.at(-1).path'),"task-calendar?days=1");
await press("task-stagger","0");
run("globalThis.confirm=()=>true");
await press("task-apply");
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="jobs/j1/stagger/apply").body)')),{Token:"ok",Target:""});
await press("task-calendar","7");
await press("task-batch");
await press("task-batch-preview");
assert.match(element("#dialogError").textContent,/请选择/);
element("#batchPick0").checked=element("#batchPick1").checked=true;
await press("task-batch-preview");
assert.deepEqual(JSON.parse(run("JSON.stringify(calls.at(-1).body.Selections)")),[{Job:"j1",Target:""},{Job:"j1",Target:"vault"}]);
assert.match(element("#detail").innerHTML,/预计全局排队 2 → 0/);
await press("task-batch-apply");
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="stagger-batches/apply").body)')),{Token:"batch"});
await press("task-calendar","7");
await press("task-batch-history");
assert.match(element("#detail").innerHTML,/查看复盘/);
await press("task-batch-detail","1");
assert.match(element("#detail").innerHTML,/实际观测/);
run('globalThis.confirm=()=>false');
await press("task-batch-restore");
assert.equal(run('calls.at(-1).path'),"stagger-batches/1");
run('globalThis.confirm=()=>true');
await press("task-batch-restore");
assert.equal(run('calls.some(c=>c.path==="stagger-batches/1/restore"&&c.method==="POST")'),true);
run("dialog.close()");
await press("page","copies");
await press("backfill-open","r1");
assert.match(element("#detail").innerHTML,/缺少记录 1/);
await press("backfill-missing");
assert.equal(run('calls.at(-1).path'),"replicas/r1/coverage?filter=missing");
await press("backfill-preview");
assert.match(element("#dialogError").textContent,/先选择/);
await press("backfill-all");
await press("backfill-preview");
assert.deepEqual(JSON.parse(run("JSON.stringify(calls.at(-1).body)")),{Origins:["v1"],Immediate:false});
assert.match(element("#detail").innerHTML,/等待计划/);
run("globalThis.confirm=()=>false");
await press("backfill-apply");
assert.equal(run('calls.at(-1).path'),"replicas/r1/backfills/preview");
run("globalThis.confirm=()=>true");
await press("backfill-apply");
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="replicas/r1/backfills/apply").body)')),{Token:"ticket"});
assert.match(element("#detail").innerHTML,/目标离线/);
await press("backfill-retry");
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="backfills/11/retry").body)')),{Token:"again"});
await press("backfill-history");
assert.match(element("#detail").innerHTML,/批次进度/);
run("dialog.close()");
await press("page","home");
await press("diagnose","local");
assert.equal(run('calls.filter(c=>c.path==="diagnostics/local"&&c.method==="POST").length'),1);
run('data.diagnostics={Checks:[],History:[{id:"9",mode:"auto",actor:"@system",started:"1200",ended:"1234",total:"7",changed:"1",recovered:"1",failed:"0"}]}');
await press("page","diagnostics");
assert.match(body(),/巡检历史/);
run('data.diagnostics.Schedule={Policy:{LocalMinutes:60,ConnectionMinutes:0,Failures:1,KeepDays:0},Token:"rev"};render()');
await press("diagnostic-policy");
const policy=element("#diagnosticPolicy");
for(const [key,value] of Object.entries({LocalMinutes:"10",ConnectionMinutes:"30",Failures:"2",KeepDays:"90"}))policy.elements[key]={value};
run("globalThis.confirm=msg=>{globalThis.warning=msg;return false}");
await policy.onsubmit({preventDefault(){}});
assert.match(run("warning"),/30 分钟.*\n.*90 天/);
assert.equal(run('calls.some(c=>c.path==="diagnostics/policy")'),false);
run("globalThis.confirm=()=>true");
await policy.onsubmit({preventDefault(){}});
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="diagnostics/policy"))')),
 {path:"diagnostics/policy",method:"PUT",body:{Token:"rev",Diagnostics:{LocalMinutes:10,ConnectionMinutes:30,Failures:2,KeepDays:90}}});
run('Object.assign(data.diagnostics.Schedule,{Groups:[],Objects:[{kind:"s",name:"docs",category:"source",id:"docs"}]});render()');
const group=element("#diagnosticGroup");
group.elements.Mode={value:"interval"};
await press("diagnostic-group");
group.querySelectorAll=()=>[{value:"s"}];
for(const [key,value] of Object.entries({Name:"files",Minutes:"15",Start:"",End:""}))group.elements[key]={value};
await group.onsubmit({preventDefault(){}});
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="diagnostic-groups/save").body.DiagnosticGroup)')),
 {ID:"",Token:"",Name:"files",Minutes:15,Start:0,End:0,Members:["s"]});
for(const [key,value] of Object.entries({LeadMinutes:"15",Repeat:"weekly",Start:"2026-12-20T10:00",End:"2026-12-20T12:00"}))group.elements[key]={value};
for(const key of ["Copies","Drills","Backups"])group.elements[key]={checked:key==="Copies"};
await press("diagnostic-group");
await group.onsubmit({preventDefault(){}});
const savedWindow=JSON.parse(run('JSON.stringify(calls.filter(c=>c.path==="diagnostic-groups/save").at(-1).body.DiagnosticGroup)'));
assert.equal(savedWindow.Window.Repeat,"weekly");
assert.equal(savedWindow.Window.Copies,true);
assert.equal(savedWindow.Window.Backups,false);
assert.ok(savedWindow.Window.Zone);
assert.equal(savedWindow.Window.LeadMinutes,15);
run('data.diagnostics.Schedule.Groups=[{ID:"g",Token:"rev1",Name:"files",Members:["s"],Minutes:15}]');
await press("diagnostic-remove","g");
assert.equal(run('calls.find(c=>c.path==="diagnostic-groups/delete").body.DiagnosticGroup.Token'),"rev1");
await press("diagnostic-calendar","30");
assert.match(element("#detail").innerHTML,/没有维护计划/);
await press("diagnostic-calendar","90");
assert.equal(run('calls.at(-1).path'),"maintenance-calendar?days=90");
run("dialog.close()");
await press("diagnostic-detail","9");
assert.match(element("#detail").innerHTML,/已恢复/);
run("dialog.close()");
await press("page","home");
await press("risk-area","backup");
assert.match(body(),/主备份 · 1 项/);
await press("risk-job","j1");
assert.match(body(),/当前任务 · 合同/);
await press("page","home");
run('data.reminders={Token:"r1",Policy:{UnclaimedMinutes:5,EscalateMinutes:30,RepeatMinutes:10,Zone:"Asia/Shanghai",QuietStart:"22:00",QuietEnd:"07:00"}}');
await press("reminders-edit");
const reminder=element("#reminderForm");
for(const [k,v] of Object.entries(run("data.reminders.Policy")))reminder.elements[k]={value:String(v)};
await reminder.onsubmit({preventDefault(){}});
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="reminders"))')),
 {path:"reminders",method:"PUT",body:{Token:"r1",Reminders:JSON.parse(run("JSON.stringify(data.reminders.Policy)"))}});
await press("incident-detail","7");
const note=element("#incidentNote");
note.elements.Reason={value:" 已检查容量 "};
await note.onsubmit({preventDefault(){}});
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="incidents/7/notes"))')),
 {path:"incidents/7/notes",method:"POST",body:{Token:"17",Reason:"已检查容量"}});
await press("focus","active");
assert.match(body(),/显示全部记录/);
await press("history","j1");
assert.match(run("historyPath()"),/job=j1/);
assert.match(body(),/下一页/);
await press("nextVersions");
assert.match(run("historyPath()"),/before=210/);
await press("prevVersions");
assert.match(body(),/第 1 页/);
await press("clearFilters");
assert.doesNotMatch(run("historyPath()"),/job=j1/);
await press("job","j1");
const form=element("#editor");
const submit=()=>form.onsubmit({preventDefault(){},target:form});
await submit();
assert.match(element("#review").innerHTML,/09:00/);
assert.equal(run('calls.filter(c=>c.path==="jobs/j1"&&c.method==="PUT").length'),0);
element("#back").onclick();
await submit();
await submit();
assert.equal(run('calls.filter(c=>c.path==="jobs/j1"&&c.method==="PUT").length'),1);
assert.equal(run('calls.filter(c=>c.path==="jobs/preview").length'),2);
await press("freshness","j1");
const freshness=element("#freshnessForm");
freshness.elements.MaxHours={value:"36"};
freshness.elements.GraceMinutes={value:"60"};
await freshness.onsubmit({preventDefault(){}});
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="jobs/j1/freshness"))')),
 {path:"jobs/j1/freshness",method:"PUT",body:{Token:"reviewed",Freshness:{MaxHours:36,GraceMinutes:60}}});
run('data.replicas=[{id:"r1",name:"合同",target:"vault",lagHours:"24",maxHours:"0",revision:"reviewed"}]');
await press("replica-freshness","r1");
const limits=element("#replicaLimits");
limits.elements.LagHours={value:"12"};
limits.elements.MaxHours={value:"36"};
await limits.onsubmit({preventDefault(){}});
assert.deepEqual(JSON.parse(run('JSON.stringify(calls.find(c=>c.path==="replicas/r1/freshness"))')),
 {path:"replicas/r1/freshness",method:"POST",body:{Token:"reviewed",ReplicaLimits:{LagHours:12,MaxHours:36}}});
run('page="versions"; data.me.Role="auditor";render()');
assert.doesNotMatch(body(),/浏览 \/ 恢复/);
run('data.me.Role="restorer";render()');
assert.match(body(),/浏览 \/ 恢复/);
assert.doesNotMatch(body(),/读回校验/);
console.log("首页筛选、任务日历与冲突筛选、错峰建议确认、补复制预览与重试、本机巡检、巡检策略确认、分组增删、周期维护、维护日历与提前提醒、巡检历史对比、风险跳转、提醒策略、告警备注、历史翻页、计划确认、备份与副本时效、角色操作与阶段进度的离线渲染检查通过。");
