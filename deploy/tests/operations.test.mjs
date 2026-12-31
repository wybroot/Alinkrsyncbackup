import {test} from "node:test";
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import vm from "node:vm";
import {createHash,webcrypto} from "node:crypto";

function consoleUI(){
 const nodes=new Map();
 function element(selector){
  if(!nodes.has(selector))nodes.set(selector,{dataset:{},replaceChildren(){this.innerHTML=""},elements:{namedItem(){return {}}}});
  return nodes.get(selector);
 }
 const ctx=vm.createContext({URLSearchParams,Blob,crypto:webcrypto,document:{querySelector:element,addEventListener(type,handler){if(type==="click")this.click=handler}},fetch:()=>new Promise(()=>{}),clearTimeout(){},AbortSignal});
 const run=s=>vm.runInContext(s,ctx);
 for(const name of ["restore","archive-review","archive-restore","operations","accounts","settings","drills","connections","wizard","freshness","lifecycle","inspections","reports","templates","flow","guard","replica-freshness","backfill","replica-retention","health","incidents","reminders","diagnostics","task-calendar","app"])run(readFileSync(new URL("../../internal/console/web/"+name+".js",import.meta.url),"utf8"));
 run(`data={me:{Role:"admin",Name:"owner"},runs:[],versions:[],jobs:[{id:"first",name:"<demo>",host:"files",due:"0"}],replicas:[],alarms:[],
 operations:{at:2000000,completed:[],failedCopies:[],runs:[{state:"succeeded",count:"3"},{state:"failed",count:"1"},{state:"canceled",count:"2"}],
 trend:[{at:"1999999",poolTotal:"100",poolFree:"5",controlTotal:"0",controlFree:"0"}],config:{version:"preview"},controlBackup:[]}}`);
 return {run,html:()=>element("#body").innerHTML,nav:()=>element("nav").innerHTML};
}
test("replica reads allow five minutes without extending ordinary requests",async()=>{
 const {run}=consoleUI();
 run(`AbortSignal={timeout:ms=>ms};
  fetch=async(_,options)=>({ok:true,json:()=>options.signal})`);
 for(const path of ["archive-points/1/timeline","archive-points/1/verify-file","archive-points/1/check-preview","archive-checks/9/retry-preview"]){
  assert.equal(await run(`api("${path}","POST",{})`),330000);
 }
 assert.equal(await run('api("archive-points/1/explore","POST",{})'),30000);
 assert.equal(await run('api("archive-restores/1/retry-preview","POST",{})'),30000);
 assert.equal(await run('api("restores/apply","POST",{})'),21600000);
});
test("primary download rejects interrupted bodies and incomplete uncompressed files",async()=>{
 const {run}=consoleUI();
 run(`let length="5",encoding=null,blob=async()=>new Blob(["abc"]);
  fetch=async()=>({ok:true,status:200,blob,headers:{get:key=>key==="Content-Type"?"application/octet-stream":key==="Content-Length"?length:encoding}})`);
 const download=()=>run('api("restores/download","POST",{})');
 await assert.rejects(download(),/下载不完整/);
 run('length="3"');
 assert.equal(await (await download()).text(),"abc");
 run('length="23";encoding="gzip"');
 assert.equal(await (await download()).text(),"abc");
 run('encoding=null;length="0";blob=async()=>new Blob([])');
 assert.equal((await download()).size,0);
 run('blob=async()=>{throw Error("stream interrupted")}');
 await assert.rejects(download(),/下载不完整/);
});
test("primary download requires a complete binary response even if the byte count matches",async()=>{
 const {run}=consoleUI();
 run(`let status=200,type="Application/Octet-Stream; charset=binary";
  fetch=async()=>({ok:true,status,blob:async()=>new Blob(["abc"]),
   headers:{get:key=>key==="Content-Type"?type:key==="Content-Length"?"3":null}})`);
 const download=()=>run('api("restores/download","POST",{})');
 assert.equal(await (await download()).text(),"abc");
 run('status=206');
 await assert.rejects(download(),/下载不完整/);
 run('status=200;type="text/html; charset=utf-8"');
 await assert.rejects(download(),/下载不完整/);
 run('type=null');
 await assert.rejects(download(),/下载不完整/);
});
test("audit filters, escaped content and spreadsheet formula protection",()=>{
 const {run,html}=consoleUI();
 run('page="audit";data.audit=[{at:"500",actor:"@worker",action:"<img>",target:" =1",outcome:"failed"}];data.nextAudit="500.1.11";render()');
 assert.match(html(),/失败/);
 assert.match(html(),/下一页/);
 assert.doesNotMatch(html(),/<img>/);
 const csv=run("auditCSV(data.audit)");
 assert.ok(csv.includes("'@worker")&&csv.includes("' =1"));
 run('auditQuery="outcome=failed";auditCursors.push(data.nextAudit)');
 assert.match(run("historyPath()"),/outcome=failed&audit=1&before=500.1.11/);
});
test("drill scheduling, reports and role boundaries",()=>{
 const {run,html,nav}=consoleUI();
 run('page="drills";data.drillPlans=[{job:"first",days:"0",mib:"256",samples:"5"}];data.drills=[{id:"a1",job:"first",name:"<demo>",actor:"admin",state:"succeeded",report:JSON.stringify({Selected:3,Restored:3,Bytes:10}),ended:"11",elapsed:"65"}];render()');
 assert.equal(run("historyPath()"),"dashboard?drills=1");
 assert.match(html(),/设置计划/);
 assert.match(html(),/查看报告/);
 assert.match(html(),/3 \/ 3 个文件/);
 assert.match(html(),/65 ms/);
 assert.match(html(),/&lt;demo&gt;/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/设置计划/);
 assert.match(html(),/立即演练/);
 run('data.me.Role="auditor";render()');
 assert.doesNotMatch(html(),/立即演练/);
 assert.match(html(),/查看报告/);
 run('data.me.Role="restorer";render()');
 assert.doesNotMatch(nav(),/恢复演练/);
});
test("drill report download preserves the version and numeric verification results",async()=>{
 const {run}=consoleUI();
 run(`let downloaded,filename,revoked;
  const URL={createObjectURL(blob){downloaded=blob;return "blob:drill"},revokeObjectURL(url){revoked=url}};
  function setTimeout(fn){fn()}
  dialog.showModal=()=>{};
  document.createElement=()=>({click(){filename=this.download}});
  const report={Digest:"abc",Selected:3,Restored:3,Bytes:12,Warnings:0,VerifyMS:110,RestoreMS:45};
  showDrillReport({id:"d17",name:"<example>",version:"snapshot17",state:"succeeded",report:JSON.stringify(report)});
  $("#saveDrill").onclick();`);
 assert.equal(run("filename"),"drill-d17.json");
 assert.equal(run("revoked"),"blob:drill");
 assert.equal(run("downloaded.type"),"application/json");
 const saved=JSON.parse(await run("downloaded.text()"));
 assert.equal(saved.scope,"primary-file-sample");
 assert.equal(saved.version,"snapshot17");
 assert.equal(saved.report.Restored,3);
 assert.equal(saved.report.RestoreMS,45);
 assert.equal(saved.algorithm,"SHA-256");
});
test("replica drills use their own routes, status and report",async()=>{
 const {run,html}=consoleUI();
 run(`page="drills";
  data.jobs[0].lastDrill="1735000000";
  data.drillPlans=[{job:"first",days:"0"},{job:"first",replica:"rep1",target:"vault",days:"7",mib:"256",samples:"5"}];
  data.drills=[{id:"r1",replica:"rep1",target:"vault",name:"demo",state:"succeeded",report:"{}",ended:"1"}];
  render();`);
 assert.match(html(),/副本 · vault/);
 assert.match(html(),/drill-run" data-id="replicas\/rep1"/);
 assert.match(html(),/drill-plan" data-id="jobs\/first"/);
 run(`let route,downloaded;api=async path=>{route=path};refresh=async()=>{};toast=()=>{};
  function confirm(){return true}
  const URL={createObjectURL(blob){downloaded=blob;return "blob:test"},revokeObjectURL(){}};
  function setTimeout(fn){fn()}
  dialog.showModal=()=>{};
  document.createElement=()=>({click(){}});`);
 await run('drillCommand("drill-run","replicas/rep1")');
 assert.equal(run("route"),"replicas/rep1/drills/run");
 await run('drillCommand("drill-report","r1")');
 run('$("#saveDrill").onclick()');
 const saved=JSON.parse(await run("downloaded.text()"));
 assert.equal(saved.scope,"replica-file-sample");
 assert.equal(saved.target,"vault");
});
test("runtime settings show differences, rollback and admin-only controls",()=>{
 const {run,html,nav}=consoleUI();
 run('page="settings";const values={Concurrency:2,RsyncKiB:0,CopyKiB:2048,BackupHours:6,CopyHours:12,EventDays:0};data.settings=[{ID:3,Origin:1,Values:values,Actor:"boss"},{ID:2,Values:{...values,Concurrency:1,EventDays:30},Actor:"staff"},{ID:1,Values:values,Actor:"@system"}];render()');
 assert.equal(run("historyPath()"),"dashboard?settings=1");
 assert.match(html(),/各一项/);
 assert.match(html(),/2048 KiB/);
 assert.match(html(),/不按天清理/);
 assert.match(html(),/settings-revert" data-id="2"/);
 assert.doesNotMatch(html(),/settings-revert" data-id="[13]"/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(nav(),/系统配置/);
 assert.doesNotMatch(html(),/预览回退/);
});
test("account actions stay separate from personal sessions",()=>{
 const {run,html}=consoleUI();
 run('page="accounts";data.accounts=[{name:"owner",role:"admin",scope:"*"},{name:"oncall",role:"operator",scope:"web"},{name:"prior",role:"disabled",scope:""}];data.sessions=[{Name:"owner",Ref:"current",Current:true},{Name:"oncall",Ref:"different"}];render()');
 assert.equal(run("historyPath()"),"dashboard?accounts=1");
 assert.match(html(),/account-enable" data-id="prior"/);
 assert.match(html(),/account-disable" data-id="oncall"/);
 assert.match(html(),/account-revoke" data-id="different"/);
 assert.doesNotMatch(html(),/account-disable" data-id="owner"|account-revoke" data-id="current"/);
 run('data.me.Role="restorer";data.sessions.pop();delete data.accounts;render()');
 assert.match(html(),/修改密码/);
 assert.doesNotMatch(html(),/账号管理|新增账号|oncall|结束会话<\/button>/);
});
test("control backup integrity takes priority over previous successes",()=>{
 const {run,html}=consoleUI();
 run('page="operations";data.operations.config.control=true;data.operations.controlBackup=[{at:"100"}];render()');
 assert.match(html(),/待复核/);
 run('data.operations.controlBackup[0].checked="110";render()');
 assert.match(html(),/>复核通过<small>/);
 run('data.alarms.push({job:"@system",kind:"control",message:"校验失败"});render()');
 assert.match(html(),/控制备份异常/);
 assert.match(html(),/校验失败/);
 assert.doesNotMatch(html(),/>复核通过<small>/);
});
test("health checks, success denominator, unavailable samples, safe display",()=>{
 const {run,html,nav}=consoleUI();
 run('page="operations";render()');
 assert.match(html(),/75\.0%/);
 assert.match(html(),/需处理/);
 assert.match(html(),/暂无有效采样/);
 assert.match(html(),/class="critical"/);
 assert.match(html(),/系统配置/);
 assert.match(html(),/&lt;demo&gt;/);
 run('data.operations.runs=[];data.operations.config=null;data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/NaN|系统配置/);
 assert.match(nav(),/运维中心/);
 run('data.me.Role="auditor";render()');
 assert.doesNotMatch(nav(),/运维中心|日志查询/);
});
test("filters and paging stay independent across event and version pages",()=>{
 const {run,html}=consoleUI();
 run('page="events";eventQuery="job=first";eventCursors.push("88");data.nextEvent="38";data.events=[{run:"a",message:"<b>message</b>"}];render()');
 assert.match(html(),/上一页/);
 assert.match(html(),/下一页/);
 assert.match(html(),/&lt;b&gt;message/);
 assert.equal(run("historyPath()"),"dashboard?job=first&events=1&before=88");
 run('page="versions";render()');
 assert.equal(run("historyPath()"),"dashboard?history=1&before=");
});

test("connection templates, fields and administrator navigation",()=>{
 const {run,html,nav}=consoleUI();
 run('page="connections";data.profiles={};render()');
 assert.match(html(),/-profiles/);
 run('data.profiles={linux:"local",remote:"s3"};data.connections={doc:{Name:"<demo>",ID:"doc",Profile:"linux",Path:"files"}};render()');
 assert.equal(run("historyPath()"),"dashboard?connections=1");
 assert.match(html(),/新增副本目标/);
 assert.match(html(),/新增来源/);
 assert.match(html(),/&lt;demo&gt;/);
 assert.match(run('connectionFields("mysql")'),/DDLPaused/);
 assert.doesNotMatch(run('connectionFields("postgresql")'),/DDLPaused/);
 assert.match(run('connectionFields("windows")'),/Windows/);
 assert.doesNotMatch(run('connectionFields("smb")+connectionFields("ssh")'),/name="Path"/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(nav(),/业务配置/);
});

test("editing a tested connection requires another preview",async()=>{
 const {run}=consoleUI();
 await run(`(async()=>{
  dialog.showModal=()=>{dialog.open=true};
  dialog.close=()=>{dialog.open=false};
  data.profiles={orders:"mysql"};
  const form=$("#connectionForm"),btn={};
  Object.assign(form,{isConnected:true,querySelector:()=>btn,querySelectorAll:()=>[]});
  globalThis.FormData=class extends Map {constructor(){super([["Database","orders"],["DDLPaused","on"],["ReserveMiB","1024"]])}};
  globalThis.requests=[];
  api=async(path,method,payload)=>{requests.push({path,payload});return {message:"ok"}};
  refresh=async()=>{};toast=()=>{};
  connectionEditor("orders");
  const submit=()=>form.onsubmit({preventDefault(){}});
  await submit();form.oninput();await submit();await submit();
 })()`);
 assert.equal(run('requests.map(r=>r.path).join(",")'),"connections/preview,connections/preview,connections/save");
 assert.equal(run("requests[0].payload.DDLPaused"),true);
 assert.equal(run("requests[2].payload.ReserveMiB"),1024);
 assert.equal(run("page"),"jobs");
});

test("wizard restricts admin options and omits stale choices",()=>{
 const {run}=consoleUI();
 assert.equal(run('wizardSteps([],true,[],{}).length'),5);
 assert.equal(run('wizardSteps([],false,[],{}).length'),3);
 assert.doesNotMatch(run('wizardSteps([],false,[],{}).flat().join("")'),/副本|自动清理|渠道/);
 assert.match(run('routeFields({hook:"webhook"},["old"])'),/渠道已移除/);
 assert.throws(()=>run('selectedRoutes({get:()=>"selected",getAll:()=>[]})'),/至少选择/);
 run(`const entries=new Map(Object.entries({Name:"  档案  ",Host:"files",Zone:"Asia/Shanghai",Cron:"0 2 * * *",Enabled:"no",RouteMode:"local",CopyCron:"0 5 * * *",Recheck:"yes",Target:"",...retainDefaults}));
  const payload=wizardPayload(entries,true,[])`);
 assert.equal(run('payload.Name'),"档案");
 assert.equal(run('payload.Enabled'),false);
 assert.equal(run('payload.Policy.Enabled'),false);
 assert.equal(run('payload.Policy.Recent'),7);
 assert.equal(run('payload.Setup.Routes.length'),0);
 assert.equal(run('payload.Setup.CopyCron'),undefined);
 assert.equal(run('payload.Recheck'),undefined);
 assert.equal(run('wizardPayload(entries,false,[]).Policy'),undefined);
});
test("primary selection and exclusion settings escape values and preserve glob syntax",()=>{
 const {run}=consoleUI();
 const html=run(`data.primaries=["cold","<unsafe>"];planFields({Primary:"cold",Exclude:["</textarea><img>","*.tmp"]})`);
 assert.match(html,/value="cold" selected/);
 assert.doesNotMatch(html,/<img>|<unsafe>/);
 assert.deepEqual(JSON.parse(run(`JSON.stringify(planValues(new Map([["Primary","cold"],["RsyncKiB","500"],["BackupHours","4"],["Exclude","*.tmp\\r\\n\\n/cache/"]])))`)),{Primary:"cold",RsyncKiB:500,BackupHours:4,Exclude:["*.tmp","/cache/"]});
});
test("schedule edits preview capacity for the job's own primary and distinguish an unavailable reading from a full disk",async()=>{
 const {run}=consoleUI();
 await run(`data.hosts=[{id:"files",name:"docs",type:"SSH"}];
  data.jobs[0].primary="cold";
  dialog.showModal=()=>{dialog.open=true};
  const edit=$("#editor");
  Object.assign(edit,{isConnected:true,querySelector:()=>({}),elements:{Cron:{value:"0 2 * * *"}}});
  $("#preset").options=[];
  globalThis.FormData=class extends Map{constructor(){super([["Name","docs"],["Enabled","yes"]])}};
  let currentPool={Free:1024,Status:"warning",Message:"空间预警"},requestPath;
  api=async path=>{
   requestPath=path;
   const Pool=path==="jobs/preview?job=first"?currentPool:{Free:8192};
   return {times:[],capacity:{Pool,Control:{Message:"<control>"}},primary:"cold",repo:"local"};
  };
  editor(true,"first");
  const preview=()=>edit.onsubmit({target:edit,preventDefault(){}});
  preview()`);
 const review=()=>run('$("#review").innerHTML');
 assert.equal(run("requestPath"),"jobs/preview?job=first");
 assert.match(review(),/主池 · cold/);
 assert.match(review(),/1\.0 KiB/);
 assert.match(review(),/主池 · 空间预警/);
 assert.match(review(),/控制目录 · &lt;control&gt;/);
 assert.doesNotMatch(review(),/8\.0 KiB|<control>/);
 await run('$("#back").onclick();currentPool={Free:0,Status:"unknown",Message:"未测量"};preview()');
 assert.match(review(),/主池剩余 未报告/);
 assert.doesNotMatch(review(),/0 B/);
 await run('$("#back").onclick();currentPool={Free:0,Status:"blocked"};preview()');
 assert.match(review(),/主池剩余 0 B/);
});

test("wizard back, re-preview, confirm and copy schedule",async()=>{
 const {run}=consoleUI();
 await run(`(async()=>{
  data.hosts=[{name:"<docs>",id:"files",type:"SSH"}];
  data.targets=[{label:"<vault>",id:"vault",pool:"token",selectable:"true",status:"正常"}];
  data.channels={ops:"email"};
  dialog.showModal=()=>{dialog.open=true};dialog.close=()=>{dialog.open=false};
  const form=$("#jobWizard"),btn={},items=Array.from({length:5},()=>({classList:{toggle(){}},querySelectorAll(){return []}}));
  Object.assign(form,{isConnected:true,addEventListener(){},querySelectorAll:()=>items,querySelector:s=>s==="button.primary"?btn:{},
   elements:{Host:{value:"files"},Preset:{},Cron:{},Target:{},RouteMode:{}}});
  const values={Name:"档案",Host:"files",Zone:"Asia/Shanghai",Cron:"0 2 * * *",Enabled:"yes",Cleanup:"yes",RouteMode:"selected",CopyCron:"0 5 * * *",Recheck:"yes",Target:"vault",...retainDefaults};
  globalThis.FormData=class extends Map{constructor(){super(Object.entries(values))}getAll(){return ["ops"]}};
  globalThis.calls=[];
  api=async(path,method,payload)=>{
   calls.push({path,payload});
   return {times:["main"],copyTimes:["copy"],capacity:{Control:{},Pool:{Free:0,Status:"unknown",Message:"未测量"}},repo:"local"};
  };
  refresh=async()=>{};toast=()=>{};
  jobWizard();
  const submit=()=>form.onsubmit({preventDefault(){}});
  await submit();await submit();await submit();await submit();
  globalThis.reviewText=items[4].innerHTML;
  $("#wizardBack").onclick();values.CopyCron="0 6 * * *";await submit();await submit();
 })()`);
 assert.match(run('reviewText'),/&lt;vault&gt;/);
 assert.match(run('reviewText'),/&lt;docs&gt;/);
 assert.match(run('reviewText'),/copy/);
 assert.match(run('reviewText'),/主池剩余 未报告/);
 assert.match(run('reviewText'),/主池 · 未测量/);
 assert.equal(run('calls.map(x=>x.path).join(",")'),"jobs/preview,jobs/preview,jobs");
 assert.equal(run("calls[0].payload.Setup.CopyCron"),"0 5 * * *");
 assert.equal(run("calls[2].payload.Setup.CopyCron"),"0 6 * * *");
 assert.equal(run("calls[2].payload.Token"),"token");
 assert.equal(run("calls[2].payload.Setup.Routes[0]"),"ops");
 assert.equal(run("calls[2].payload.Policy.Enabled"),true);
 assert.equal(run("calls[2].payload.Enabled"),true);
 assert.equal(run("calls[1].payload===calls[2].payload"),true);
});

test("archived plans retain recovery and hide new backups",()=>{
 const {run,html}=consoleUI();
 run('data.jobs[0].archived="1";page="jobs";render()');
 assert.match(html(),/已归档/);
 assert.match(html(),/查看版本/);
 assert.match(html(),/任务管理/);
 assert.doesNotMatch(html(),/立即备份|编辑计划|保留策略/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/任务管理/);
 run('data.jobs[0].archived="0";render()');
 assert.match(html(),/立即备份/);
 assert.match(html(),/任务管理/);
});
test("lifecycle controls depend on role, activity and deletion eligibility",()=>{
 const {run}=consoleUI();
 run('const view={Config:{Name:"<name>",Host:"web",Cron:"0 2 * * *",Zone:"UTC",Policy:retainDefaults,Enabled:true},Busy:true};');
 assert.match(run('managementHTML(view,false)'),/暂停计划/);
 assert.match(run('managementHTML(view,false)'),/保留时区 UTC/);
 run('view.Config.Policy={...retainDefaults,Zone:"Asia/Shanghai"}');
 assert.match(run('managementHTML(view,true)'),/保留时区 Asia\/Shanghai/);
 assert.doesNotMatch(run('managementHTML(view,false)'),/克隆|配置变更|删除/);
 assert.doesNotMatch(run('managementHTML(view,true)'),/value="archive"/);
 run('view.Busy=false;view.History=[{actor:"<owner>",action:"启用",body:JSON.stringify(view.Config)}]');
 assert.match(run('managementHTML(view,true)'),/value="archive"/);
 assert.match(run('managementHTML(view,true)'),/&lt;owner&gt;/);
 assert.match(run('managementHTML(view,true)'),/&lt;name&gt;/);
 run('view.Config.Archived=true');
 assert.match(run('managementHTML(view,true)'),/解除归档/);
 assert.doesNotMatch(run('managementHTML(view,true)'),/value="delete"/);
 run('view.CanDelete=true');
 assert.match(run('managementHTML(view,true)'),/value="delete"/);
});

test("freshness deadlines, alerts and policy controls respect plan and role",()=>{
 const {run,html}=consoleUI();
 run('page="jobs";Object.assign(data.jobs[0],{due:"500",dataDeadline:"650",startDeadline:"660",missed:"<队列>",stale:"首次超时"});data.jobs.push({id:"other",name:"normal",due:"501"});focusList="freshness";render()');
 assert.match(html(),/时效异常 · 1/);
 assert.match(html(),/首次备份截止/);
 assert.match(html(),/启动截止/);
 assert.match(html(),/首次超时/);
 assert.match(html(),/&lt;队列&gt;/);
 assert.match(html(),/备份时效/);
 assert.doesNotMatch(html(),/normal/);
 run('data.me.Role="operator";data.jobs[0].latest="420";render()');
 assert.match(html(),/数据时效截止/);
 assert.doesNotMatch(html(),/备份时效/);
 run('data.jobs[0].due="0";render()');
 assert.match(html(),/时效异常 · 0/);
 assert.doesNotMatch(html(),/启动截止/);
 assert.equal(run('noticeKind("missed")'),"计划未启动");
 assert.equal(run('noticeKind("freshness")'),"恢复点时效");
});
test("job filters separate archives from tasks needing their first backup",()=>{
 const {run,html}=consoleUI();
 run('page="jobs";data.jobs.push({id:"arch",name:"已封存样例",archived:"1",due:"0"},{id:"daily",name:"每日计划",due:"42",latest:"42"});focusList="unprotected";render()');
 assert.match(html(),/暂无可用版本 · 1/);
 assert.match(html(),/&lt;demo&gt;/);
 assert.doesNotMatch(html(),/已封存样例|每日计划/);
 run('focusList="archived";render()');
 assert.match(html(),/已封存样例/);
 assert.doesNotMatch(html(),/立即备份/);
 run('focusList="scheduled";render()');
 assert.match(html(),/每日计划/);
 assert.doesNotMatch(html(),/已封存样例/);
});

test("restore selection requires explicit scope and preserves paths across pages",()=>{
 const {run}=consoleUI();
 assert.throws(()=>run("restoreSelection(new Set(),false)"),/勾选/);
 assert.equal(run("JSON.stringify(restoreSelection(new Set(),true))"),"{}");
 assert.equal(run('restoreSelection(new Set(["docs/a","other/file","docs/a"]),false).Paths.join(",")'),"docs/a,other/file");
 assert.throws(()=>run("restoreSelection(new Set(Array.from({length:101},(_,i)=>String(i))),false)"),/100/);
 assert.match(run('selectionSummary(["<img>"])'),/&lt;img&gt;/);
});
async function openDeletedPath({removeDestination,changed,path="docs/old"}={}){
 const {run}=consoleUI();
 run(`data.versions=[{job:"first",id:"now",name:"job"}];
 data.destinations=[{id:"alpha"},{id:"beta",replace:"true"}];
 const form=$("#restoreForm"),target={value:"alpha"},policy={options:[{},{},{}]};
 form.isConnected=true;form.elements={Target:target,Policy:policy};
 dialog.showModal=()=>{dialog.open=true;target.value="alpha";$("#fileScope").value="selected"};
 $("#fileResults").querySelectorAll=()=>[];
 $("#fileBase").add=()=>{};
 globalThis.Option=class{constructor(text,value){this.text=text;this.value=value}};
 target.add=option=>target.placeholder=option;
 const file={Path:${JSON.stringify(path)},Kind:"file"},calls=[];
 // A single-line search input strips CR and LF when assigned a value.
 let searchText="";
 Object.defineProperty($("#fileSearch"),"value",{
  get(){return searchText},set(value){searchText=value.replace(/[\\r\\n]/g,"")}
 });
 api=async(path,method,body)=>{
  calls.push({path,body});
  if(path==="restores/preview")return {id:"p",report:{}};
  if(body.Exact)return {Items:[file]};
  if(body.Compare)return {Items:[{...file,Change:"deleted"}],Counts:{deleted:1}};
  return {Items:[],Versions:[{id:"old"}]};
 };
 restoreEditor("now")`);
 await new Promise(setImmediate);
 await run('target.value="beta";target.onchange();policy.value="replace";$("#fileBase").value="old";$("#fileBase").onchange()');
 if(removeDestination)run("data.destinations.pop()");
 run('form.onclick({target:{closest:()=>({dataset:{previous:"0"}})}})');
 if(changed)run(`data.destinations[1]={...data.destinations[1],...${JSON.stringify(changed)}}`);
 await new Promise(setImmediate);
 run('$("#fileResults").onchange({target:{dataset:{pick:"0"},checked:true}})');
 return run;
}
test("a deleted path keeps its original line breaks through searches and comparison changes",async()=>{
 for(const path of ["docs/a\nb","docs/a\rb","docs/a\r\nb"]){
  const run=await openDeletedPath({path});
  for(const action of ['$("#findEntry").onclick()','$("#fileBase").value="next";$("#fileBase").onchange()',
    '$("#fileChange").value="added";$("#fileChange").onchange()']){
   assert.equal(run('$("#fileSearch").value'),JSON.stringify(path));
   await run(action);
   assert.equal(run("calls.at(-1).body.Path"),path);
  }
  await run('$("#fileSearch").oninput();$("#findEntry").onclick()');
  assert.equal(run("calls.at(-1).body.Path"),JSON.stringify(path));
  await run('$("#fileHome").onclick()');
  assert.equal(run('$("#fileSearch").value'),"");
 }
});
test("editing a displayed base path searches literal text without decoding escapes",async()=>{
 const run=await openDeletedPath({path:"a\nb"});
 await run('$("#fileSearch").value="a\\\\nb";$("#fileSearch").oninput();$("#findEntry").onclick()');
 assert.equal(run("calls.at(-1).body.Path"),"a\\nb");
 assert.equal(run('$("#fileSearch").value'),"a\\nb");
});
test("primary restore explains hidden names without blocking visible choices",async()=>{
 const run=await openDeletedPath();
 await run('api=async()=>({Items:[file],Hidden:1});$("#fileHome").onclick()');
 assert.match(run('$("#fileLocation").innerHTML'),/1 个非 UTF-8 路径.*单选可见文件.*命令行隔离恢复/);
 assert.match(run('$("#fileResults").innerHTML'),/data-pick/);
});
test("opening a deleted path previews the base version in the chosen primary restore destination",async()=>{
 const run=await openDeletedPath();
 assert.equal(run("target.value"),"beta");
 assert.equal(run("policy.value"),"skip");
 run('form.onsubmit({preventDefault(){}})');
 assert.deepEqual(JSON.parse(run("JSON.stringify(calls.at(-1))")),{path:"restores/preview",body:{Version:"old",Target:"beta",Policy:"skip",Paths:["docs/old"]}});
});
test("opening a deleted path requires a new choice if the restore destination disappears",async()=>{
 const run=await openDeletedPath({removeDestination:true});
 assert.equal(run("target.value"),"");
 assert.equal(run("target.placeholder.disabled"),true);
 run("form.onsubmit({preventDefault(){}})");
 await new Promise(setImmediate);
 assert.match(run('$("#dialogError").textContent'),/请重新选择恢复目标/);
 assert.equal(run('calls.some(r=>r.path==="restores/preview")'),false);
 run('target.value="alpha";target.onchange();form.onsubmit({preventDefault(){}})');
 assert.equal(run("calls.at(-1).body.Target"),"alpha");
});
test("switching to a deleted path rechecks same-name destinations while the base loads",async()=>{
 for(const changed of [{type:"原服务器"},{original:"files"},{replace:"false"},{owners:"true"}]){
  const run=await openDeletedPath({changed});
  assert.equal(run("target.value"),"");
  run("form.onsubmit({preventDefault(){}})");
  await new Promise(setImmediate);
  assert.match(run('$("#dialogError").textContent'),/请重新选择恢复目标/);
  assert.equal(run('calls.some(r=>r.path==="restores/preview")'),false);
  run('target.value="beta";target.onchange();form.onsubmit({preventDefault(){}})');
  assert.equal(run("calls.at(-1).body.Target"),"beta");
 }
});
test("primary downloads do not save a delayed response in a new session",async()=>{
 for(const change of ["","data=null",'data.me.CSRF="new"']){
  const run=await openDeletedPath();
  const pending=run(`let saved="";
   file.Bytes=3;
   file.SHA256="${createHash("sha256").update("abc").digest("hex")}";
   api=async(path,method,body)=>{calls.push({path,body});return new Blob(["abc"])};
   data.me.CSRF="old";
   document.createElement=()=>({click(){saved=this.download}});
   globalThis.URL={createObjectURL:()=>"blob:local"};
   globalThis.setTimeout=()=>{};
   form.onclick({target:{closest:()=>({dataset:{download:"0"}})}})`);
  run(change);
  await pending;
  assert.equal(run("calls.at(-1).path"),"restores/download");
  assert.equal(run("saved"),change?"":"old");
 }
});
test("primary downloads compare decoded bytes with the selected manifest entry before saving",async()=>{
 const run=await openDeletedPath();
 run(`let bytes=3,saved=0;
  api=async()=>new Blob([new Uint8Array(bytes)]);
  document.createElement=()=>({click(){saved++}});
  globalThis.URL={createObjectURL:()=>"blob:local"};
  globalThis.setTimeout=()=>{};
  const download=()=>form.onclick({target:{closest:()=>({dataset:{download:"0"}})}})`);
 for(const [expected,actual] of [[3,2],[3,4],[3,0],[0,1],[0,0],[3,3]]){
  const hash=createHash("sha256").update(Buffer.alloc(expected)).digest("hex");
  await run(`file.Bytes=${expected};file.SHA256="${hash}";bytes=${actual};saved=0;download()`);
  assert.equal(run("saved"),Number(expected===actual));
  if(expected!==actual)assert.match(run('$("#dialogError").textContent'),/下载不完整/);
  else assert.equal(run('$("#dialogError").textContent'),"");
 }
});
test("primary downloads reject same-length changes and missing verification before creating a URL",async()=>{
 const run=await openDeletedPath();
 const digest=createHash("sha256").update("abc").digest("hex");
 run(`let content="abd",urls=0,requests=0;
  file.Bytes=3;file.SHA256="${digest}";
  api=async()=>{requests++;return new Blob([content])};
  document.createElement=()=>({click(){}});
  globalThis.URL={createObjectURL:()=>{urls++;return "blob:local"}};
  globalThis.setTimeout=()=>{};
  const download=()=>form.onclick({target:{closest:()=>({dataset:{download:"0"}})}})`);
 await run("download()");
 assert.equal(run("urls"),0);
 assert.match(run('$("#dialogError").textContent'),/下载不完整.*SHA-256/);
 await run('content="abc";delete file.SHA256;download()');
 assert.equal(run("urls"),0);
 assert.match(run('$("#dialogError").textContent'),/清单/);
 await run(`file.SHA256="${digest}";crypto=undefined;download()`);
 assert.equal(run("urls"),0);
 assert.match(run('$("#dialogError").textContent'),/HTTPS/);
 assert.equal(run("requests"),1);
 await run('crypto={subtle:{digest:async()=>{throw Error("unavailable")}}};download()');
 assert.equal(run("requests"),2);
 assert.equal(run("urls"),0);
 assert.match(run('$("#dialogError").textContent'),/未保存文件.*隔离恢复/);
});
test("session change during browser verification prevents saving the primary download",async()=>{
 const run=await openDeletedPath();
 await run(`file.Bytes=3;file.SHA256="${createHash("sha256").update("abc").digest("hex")}";
  api=async()=>new Blob(["abc"]);data.me.CSRF="first";
  const subtle=crypto.subtle;
  crypto={subtle:{digest(...args){data.me.CSRF="second";return subtle.digest(...args)}}};
  let urls=0;
  globalThis.URL={createObjectURL:()=>{urls++;return "blob:local"}};
  document.createElement=()=>({click(){}});
  globalThis.setTimeout=()=>{};
  form.onclick({target:{closest:()=>({dataset:{download:"0"}})}})`);
 assert.equal(run("data.me.CSRF"),"second");
 assert.equal(run("urls"),0);
});
test("late apply and rollback failures leave the new dialog intact",async()=>{
 for(const rollback of [true,false])for(const switched of [true,false]){
  const {run}=consoleUI();
  const pending=run(`const notices=[];
   let refreshes=0;
   toast=m=>notices.push(m);refresh=async()=>refreshes++;
   dialog.showModal=()=>dialog.open=true;dialog.close=()=>dialog.open=false;
   data.me.CSRF="current";
   api=async()=>{throw Object.assign(Error("旧操作失败"),{status:409})};
   confirmDelivery("id","beta",true,${rollback},"");
   const form=$("#applyRestore");
   form.isConnected=true;form.querySelector=()=>({});form.elements.Confirm={value:"beta"};
   form.onsubmit({target:form,preventDefault(){}})`);
  run('form.isConnected=false;show("浏览与恢复","新版本");$("#dialogError").textContent="新版本提示"');
  if(switched)run('data.me.CSRF="other"');
  await pending;
  assert.equal(run('$("#dialogError").textContent'),"新版本提示");
  assert.equal(run("refreshes"),switched?0:1);
  assert.equal(run("notices.length"),switched?1:2);
  if(!switched)assert.equal(run("notices.at(-1)"),"beta · 旧操作失败");
 }
});
test("lost primary restore and rollback replies keep the correct ID without replaying writes",async()=>{
 for(const rollback of [false,true]){
  const {run}=consoleUI();
  const submit=run(`dialog.close=()=>dialog.open=false;dialog.showModal=()=>dialog.open=true;
   const calls=[],notices=[],op=${rollback}?"rollback":"apply";
   const click=(action,id)=>document.click({target:{closest:()=>({dataset:{do:action,id}})}});
   toast=m=>notices.push(m);refresh=async()=>{};
   data.me.CSRF="original";deliveryCursors.push("500");
   let row={id:"r1",target:"beta",origin:"first",state:"succeeded",operation:op};
   let session=data.me.CSRF;
   api=async(path,method)=>{
    calls.push(path);
    if(method==="POST")throw Object.assign(Error("未能保存 <details>"),{status:500});
    return {me:{CSRF:session},deliveries:[row]};
   };
   confirmDelivery("r1","beta",true,${rollback},"");
   const form=$("#applyRestore");
   form.querySelector=()=>({});form.elements.Confirm={value:"beta"};
   form.onsubmit({target:form,preventDefault(){}})`);
  await submit;
  const warning=()=>run('$("#deliveryWarnings").innerHTML');
  assert.match(warning(),rollback?/未能确认回退结果/:/未能确认恢复结果/);
  assert.match(warning(),/恢复 ID r1/);
  assert.match(warning(),/勿重复提交/);
  assert.match(warning(),/未能保存 &lt;details&gt;/);
  assert.doesNotMatch(warning(),/<details>/);
  run('deliveryCursors=[""];const check=()=>click("check-delivery",op+":r1");const original=row');
  for(const change of ['row={...original,id:"other"}','row={...original,target:"other"}','row={...original,operation:"preview"}','row=original;session="new"']){
   await run(change+';check()');
   assert.equal(run("dialog.open"),false);
  }
  await run('session="original";check()');
  assert.equal(run("calls.at(-1)"),"dashboard?deliveryBefore=500");
  assert.equal(run("dialog.open"),true);
  assert.match(run('$("#detail").innerHTML'),/恢复 ID r1/);
  assert.equal(run('calls.filter(path=>path.startsWith("restores/")).length'),1);
  if(rollback)run("signedOut()");
  else await run('click("dismiss-delivery",op+":r1")');
  assert.equal(warning(),"");
 }
});
test("only uncertain primary writes need follow-up and late responses respect other sessions",async()=>{
 for(const [response,uncertain] of [
  ['throw Error("offline")',true],['throw Object.assign(Error("timeout"),{status:408})',true],
  ['return {id:"other",report:{State:"succeeded"}}',true],['return {id:"r",report:{State:"reverted"}}',true],
  ['throw Object.assign(Error("rejected"),{status:403})',false],['throw Object.assign(Error("conflict"),{status:409})',false],
  ['return {id:"r",report:{State:"partial"}}',false],['data.me.CSRF="new";throw Error("offline")',false]
 ]){
  const {run}=consoleUI();
  await run(`dialog.close=()=>dialog.open=false;dialog.showModal=()=>dialog.open=true;
   toast=()=>{};refresh=async()=>{};data.me.CSRF="original";
   api=async()=>{${response}};
   confirmDelivery("r","safe",false,false,"");
   const form=$("#applyRestore");form.querySelector=()=>({});
   form.onsubmit({target:form,preventDefault(){}})`);
  assert.equal(Boolean(run('$("#deliveryWarnings").innerHTML')),uncertain,response);
 }
});

test("primary preview drops responses after the selected files, scope, destination or policy change",async()=>{
 for(const change of [
  '$("#fileResults").onchange({target:{dataset:{pick:"0"},checked:false}})',
  '$("#fileScope").value="all";$("#fileScope").onchange()',
  'target.value="alpha";target.onchange()',
  'policy.value="replace"'
 ]){
  const run=await openDeletedPath();
  run('form.onsubmit({preventDefault(){}})');
  run(change);
  await new Promise(setImmediate);
  assert.doesNotMatch(run('$("#detail").innerHTML'),/id="applyRestore"/,change);
  assert.match(run('$("#dialogError").textContent'),/重新预览/);
  assert.equal(run("form.inert"),false);
 }
});
test("primary preview rechecks the destination after dashboard refreshes",async()=>{
 const run=await openDeletedPath();
 run('form.onsubmit({preventDefault(){}});const original=data.destinations;data.destinations=[original[0],{...original[1],owners:"true"}]');
 await new Promise(setImmediate);
 assert.doesNotMatch(run('$("#detail").innerHTML'),/id="applyRestore"/);
 assert.match(run('$("#dialogError").textContent'),/恢复目标已变化/);
 run('data.destinations=[];form.onsubmit({preventDefault(){}})');
 await new Promise(setImmediate);
 assert.equal(run('calls.filter(c=>c.path==="restores/preview").length'),1);
 run('data.destinations=original.map(d=>({...d}));policy.value="replace";form.onsubmit({preventDefault(){}})');
 await new Promise(setImmediate);
 const body=run('$("#detail").innerHTML');
 assert.match(body,/id="applyRestore"/);
 assert.match(body,/版本 old/);
 assert.match(body,/<li>docs\/old<\/li>/);
 assert.match(body,/beta · 覆盖重名/);
 assert.match(body,/输入目标名称 beta 确认/);
});
test("whole-version preview confirms only in the editor that requested it",async()=>{
 for(const replaced of [false,true]){
  const run=await openDeletedPath();
  run('$("#fileScope").value="all";$("#fileScope").onchange();form.onsubmit({preventDefault(){}})');
  if(replaced)run('form.isConnected=false;show("浏览与恢复","新版本")');
  await new Promise(setImmediate);
  assert.equal(run("calls.at(-1).body.Paths"),undefined);
  const body=run('$("#detail").innerHTML');
  if(replaced)assert.equal(body,"新版本");
  else{
   assert.match(body,/id="applyRestore"/);
   assert.match(body,/整个版本/);
   assert.doesNotMatch(body,/docs\/old/);
  }
 }
});

test("manifest entries show changes, skip links and prevent deleted-file selection",()=>{
 const {run}=consoleUI();
 const rows=run('fileRows([{Path:"docs/<demo>",Kind:"file",Bytes:2,Change:"content",Modified:0},{Path:"docs/f",Kind:"dir",Change:"added",Modified:0}],new Set(["docs/<demo>"]),true)');
 assert.match(rows,/内容变化/);
 assert.match(rows,/docs\/&lt;demo&gt;/);
 assert.match(rows,/checked/);
 assert.match(rows,/data-open="1"/);
 assert.match(rows,/data-download="0"/);
 const gone=run('fileRows([{Path:"gone",Kind:"file",Change:"deleted",Modified:0},{Path:"old",Kind:"link",Modified:0}],new Set(),true)');
 assert.match(gone,/已删除/);
 assert.doesNotMatch(gone,/data-pick|data-open|data-download/);
});

test("inspection roles, filtering, progress and incident controls",()=>{
 const {run,html,nav}=consoleUI();
 run(`page="inspections";inspectionJob="first";
 data.inspectionPlans=[{job:"first",name:"<demo>",days:"30",enabled:"1",total:"2",pending:"1",bytes:"100",failed:"1"}];
 data.inspectionIssues=[{job:"first",name:"<demo>",origin:"abc",message:"<issue>",enabled:"1"}];
 data.inspections=[{job:"first",name:"<demo>",origin:"abc",state:"running",done:"50",bytes:"100",phase:"读回"}];render()`);
 assert.equal(run("historyPath()"),"dashboard?inspections=1&job=first");
 assert.match(html(),/全量巡检/);
 assert.match(run('inspectionSummary({count:"3",skipped:"2"})'),/队列 3 份，跳过占用中的副本 2 份/);
 assert.doesNotMatch(run('inspectionSummary({count:"1",skipped:"0"})'),/跳过/);
 assert.match(html(),/调整周期/);
 assert.match(html(),/50%/);
 assert.match(html(),/重新校验/);
 assert.match(html(),/&lt;issue&gt;/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/调整周期/);
 run('data.me.Role="auditor";render()');
 assert.doesNotMatch(html(),/data-do="inspection-run"|data-do="verify"/);
 run('data.me.Role="restorer";render()');
 assert.doesNotMatch(nav(),/完整性巡检/);
});

test("inspection reports export metadata with final status",async()=>{
 const {run}=consoleUI();
 run(`let saved;
 const URL={createObjectURL(blob){saved=blob;return "blob:report"},revokeObjectURL(){}};
 function setTimeout(fn){fn()}
 dialog.showModal=()=>{};
 document.createElement=()=>({click(){}});
 inspectionReport({id:"i1",name:"docs",origin:"abc",target:"vault",state:"failed",digest:"digest",started:"10",ended:"20",bytes:"1024"});
 $("#inspectionDownload").onclick()`);
 const report=JSON.parse(await run("saved.text()"));
 assert.equal(report.state,"failed");
 assert.equal(report.elapsedSeconds,10);
 assert.equal(report.digest,"digest");
 assert.equal(report.location,"副本 · vault");
});

test("reports scope, totals, forecast and manual refresh selection",()=>{
 const {run,html,nav}=consoleUI();
 run(`const drill={Success:1,Partial:1,Failed:0,Interrupted:0};
 const summary={Success:3,Failed:1,Canceled:1,Interrupted:0,UnknownSize:0,Covered:2,Bytes:1000,Primary:drill,Replica:drill};
 data.report={Start:"2026-01-01",End:"2026-01-01",Zone:"UTC+08:00",At:123,Job:"",Daily:[{Label:"2026-01-01",...summary}],Jobs:[{Label:"<demo>",ID:"first",...summary}],Total:summary,Forecast:{Samples:25,First:1,Last:86401,Free:200,Total:1000,DailyGrowth:50,Days:3,Status:"正常"}};
 page="reports";render()`);
 assert.match(html(),/75.0%/);
 assert.match(html(),/66.7%/);
 assert.match(html(),/符合演练选取条件/);
 assert.match(html(),/覆盖率按登记信息计算/);
 assert.match(html(),/约 3 天/);
 assert.match(html(),/&lt;demo&gt;/);
 assert.equal(run("reportRate(0,0)"),"—");
 assert.equal(run('reportQuery="reportJob=first";historyPath()'),"dashboard?reports=1&reportJob=first");
 run('data.me.Role="auditor";render()');
 assert.match(nav(),/统计报表/);
 run('data.me.Role="restorer";render()');
 assert.doesNotMatch(nav(),/统计报表/);
});
test("CSV encodes names safely and keeps numeric report fields",()=>{
 const {run}=consoleUI();
 const csv=run(`(()=>{
 const d={Success:1,Partial:0,Failed:0,Interrupted:0};
 const x={...d,Canceled:0,UnknownSize:0,Covered:1,Bytes:500,Primary:d,Replica:d};
 return reportCSV({Start:"2026-02-01",End:"2026-02-01",Zone:"UTC+08:00",Daily:[],Jobs:[{Label:'=test,"x"',...x}],Total:x});
 })()`);
 assert.equal(csv.charCodeAt(0),0xfeff);
 assert.ok(csv.includes(`"'=test,""x"""`));
 assert.ok(csv.includes('"500","0","1","100.0%"'));
});

test("admin templates, eligible plans and escaped rules",()=>{
 const {run,html,nav}=consoleUI();
 run(`page="templates";data.templates=[{id:"tpl",name:"<日备>",actor:"<owner>",body:JSON.stringify({Cron:"0 2 * * *",Zone:"UTC",Policy:{Enabled:false},Target:"<pool>",Pool:"id",Routes:[]})}];
 data.jobs.push({id:"due",due:"123"},{id:"archived",due:"0",archived:"1"});render()`);
 assert.equal(run("historyPath()"),"dashboard?templates=1");
 assert.match(nav(),/策略模板/);
 assert.match(html(),/批量创建/);
 assert.match(html(),/仅站内/);
 assert.match(html(),/&lt;日备&gt;/);
 assert.doesNotMatch(html(),/<pool>|<owner>/);
 assert.equal(run('batchCandidates("pause").map(j=>j.id).join()'),"due");
 assert.equal(run('batchCandidates("resume").map(j=>j.id).join()'),"first");
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(nav(),/策略模板/);
 assert.doesNotMatch(html(),/批量创建/);
});

test("templates reuse wizard fields and confirm server preview only",async()=>{
 const {run}=consoleUI();
 const rules=JSON.parse(run(`JSON.stringify(templateRules(new URLSearchParams({Name:"daily",Cron:"0 2 * * *",Zone:"UTC",Target:"vault",RouteMode:"selected",Route:"hook",Recheck:"yes",CopyCron:"",Recent:"8",Cleanup:"yes"}),[{id:"vault",pool:"abc"}]))`));
 assert.equal(rules.Pool,"abc");
 assert.equal(rules.Policy.Recent,8);
 assert.equal(rules.Recheck,true);
 assert.deepEqual(rules.Routes,["hook"]);
 run(`const requests=[],submitEvent={preventDefault(){}},batchEl=$("#batchForm");
 batchEl.querySelector=()=>({});batchEl.isConnected=true;
 dialog.showModal=()=>dialog.open=true;dialog.close=()=>dialog.open=false;
 refresh=async()=>{};toast=()=>{};
 class FormData extends URLSearchParams{constructor(){super({Item:"0",Name0:"web"})}}
 api=async(path,method,body)=>{
  requests.push({path,method,body});
  return path.endsWith("preview")?{Ticket:"ok",Rows:[{Name:"<web>",Host:"source",Cron:"0 2 * * *",Zone:"UTC"}]}:{ids:["one"]};
 };
 data.hosts=[{id:"source",name:"demo"}];batchDialog("create",{id:"t",name:"daily",revision:"r"})`);
 await run("batchEl.onsubmit(submitEvent)");
 assert.match(run('$("#batchReview").innerHTML'),/&lt;web&gt;/);
 assert.equal(run('requests[0].body.Items[0].ID'),"source");
 run('$("#batchBack").onclick()');
 await run("batchEl.onsubmit(submitEvent)");
 assert.equal(run("requests[1].path"),"templates/preview");
 await run("batchEl.onsubmit(submitEvent)");
 assert.deepEqual(JSON.parse(run('JSON.stringify(requests[2])')),{path:"templates/apply",method:"POST",body:{Ticket:"ok"}});
});

test("task flow order, scope, cycle checks and escaped window summary",()=>{
 const {run}=consoleUI();
 run(`data.jobs.push({id:"db",name:"DB",host:"web"},{id:"files",name:"files",host:"web"},{id:"old",name:"old",archived:"1"});
 data.flows=[{job:"first",before:"db",start:"22:00",end:"02:00",retries:"1"},{job:"files",before:"first",retries:"2"}]`);
 assert.equal(run('flowOrder("files")'),"DB → <demo> → files");
 assert.throws(()=>run('flowOrder("db","files")'),/循环依赖/);
 assert.throws(()=>run('flowOrder("db","restricted")'),/权限范围/);
 assert.match(run('flowBadge(data.flows[0])'),/22:00–02:00/);
 assert.match(run('flowBadge(data.flows[1])'),/&lt;demo&gt;/);
 assert.match(run('planButtons(data.jobs[0],true)'),/任务编排/);
 assert.doesNotMatch(run('planButtons(data.jobs[0],false)'),/任务编排/);
 const form=run('flowForm("files",{Zone:"UTC",Flow:{Before:"first",Start:"",End:"",Retries:0}})');
 assert.doesNotMatch(form,/value="old"|value="files"|<demo>/);
 assert.match(form,/value="first" selected/);
 assert.match(form,/value="0" selected/);
});

test("guard expiry, review and role boundaries",()=>{
 const {run}=consoleUI();
 run('const guarded={id:"ver",locked:"1",holdUntil:"0",warning:"<alert>"}');
 assert.match(run("guardStatus(guarded)"),/&lt;alert&gt;/);
 assert.match(run("guardButtons(guarded,true)"),/复核异常/);
 assert.doesNotMatch(run("guardButtons(guarded,true)"),/解锁/);
 assert.equal(run("guardButtons(guarded,false)"),"");
 run('guarded.warning="";guarded.holdUntil="4102444800"');
 assert.doesNotMatch(run("guardButtons(guarded,true)"),/解锁/);
 assert.match(run("guardButtons(guarded,true)"),/延长保护/);
 run('guarded.holdUntil="1"');
 assert.match(run("guardButtons(guarded,true)"),/解锁/);
 assert.match(run('guardButtons({locked:"0",id:"ver",expires:"1"},false)'),/撤回并锁定/);
});

test("S3 targets show explicit Object Lock policy only when configured",()=>{
 const {run}=consoleUI();
 assert.equal(run('targetLock({type:"s3"})'),"");
 const html=run('targetTable([{id:"s3",type:"s3",lockMode:"COMPLIANCE",lockDays:"30"}])');
 assert.match(html,/COMPLIANCE · 30 天/);
 assert.match(run('targetOption({id:"s3",type:"s3",lockMode:"GOVERNANCE",lockDays:"7"})'),/GOVERNANCE 7 天/);
});

test("system diagnostic results, roles, progress and explicit remote checks",async()=>{
 const {run,html,nav}=consoleUI();
 run(`page="diagnostics";data.diagnostics={Progress:{Running:true,Mode:"connections",Started:100,Done:2,Total:4},
 Checks:[{group:"system",state:"ok",name:"rsync",message:"正常",checked:"100"},
 {group:"source",state:"failed",name:"<server>",message:"<failure>",advice:"检查来源"},
 {group:"capacity",state:"unknown",name:"主池",message:"未测量"}]};render()`);
 assert.equal(run("historyPath()"),"dashboard?diagnostics=1");
 assert.match(html(),/已检查 2 \/ 4/);
 assert.match(html(),/巡检进度/);
 assert.match(html(),/&lt;server&gt;/);
 assert.doesNotMatch(html(),/巡检并检查连接/);
 run('data.diagnostics.Progress.Running=false;render()');
 assert.match(html(),/巡检并检查连接/);
 await run('diagnosticCommand("diagnostic-filter","failed")');
 assert.doesNotMatch(html(),/rsync|未测量/);
 assert.match(html(),/检查来源/);
 const actions=await run(`(async()=>{
  const calls=[];
  refresh=async()=>{};toast=()=>{};
  api=async(...args)=>calls.push(args);
  globalThis.confirm=()=>false;
  await diagnosticCommand("diagnose","connections");
  globalThis.confirm=()=>true;
  await diagnosticCommand("diagnose","connections");
  return JSON.stringify(calls)
 })()`);
 assert.deepEqual(JSON.parse(actions),[["diagnostics/connections","POST",{}]]);
 run('data.me.Role="operator";delete data.diagnostics.Progress;render()');
 assert.match(nav(),/系统诊断/);
 assert.doesNotMatch(html(),/巡检并检查连接/);
 run('data.me.Role="restorer";render()');
 assert.doesNotMatch(nav(),/系统诊断/);
});
test("diagnostic group maintenance, membership and rights",()=>{
 const {run,html}=consoleUI();
 run(`page="diagnostics";data.diagnostics={Checks:[],Schedule:{At:100,Policy:{LocalMinutes:20,ConnectionMinutes:0,Failures:1,KeepDays:0},
 Objects:[{category:"source",name:"<host>",kind:"s",id:"files"},{category:"target",name:"vault",kind:"t",id:"vault"}],
 Groups:[{ID:"g",Name:"<group>",Minutes:15,Start:75,End:125,Members:["s"],Due:96}]}};render()`);
 assert.match(html(),/维护中/);
 assert.match(html(),/已暂停/);
 assert.match(html(),/&lt;host&gt;/);
 assert.match(html(),/&lt;group&gt;/);
 assert.match(html(),/新建巡检分组/);
 const form=run('groupForm(data.diagnostics.Schedule,{ID:"",Minutes:-1,Members:[]})');
 assert.doesNotMatch(form,/host/);
 assert.match(form,/vault/);
 assert.equal(run('Date.parse(maintenanceInput(1758607939))/1000'),1758607939);
 run('data.diagnostics.Schedule.At=125;render()');
 assert.doesNotMatch(html(),/维护中/);
 assert.match(html(),/已结束/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/巡检分组|&lt;group&gt;/);
});
test("stagger preview compares counts, hides apply when not eligible, and escapes configuration",()=>{
 const {run}=consoleUI();
 const view=run(`const suggestion={Task:"<scheduled>",Target:"<vault>",Zone:"Asia/Shanghai",Shift:-5,Token:"abc",Before:{Cron:"<expr>",Runs:7,Conflicts:7},After:{Cron:"55 1 * * *",Runs:7,Conflicts:0},Samples:4,Seconds:300};staggerHTML(suggestion)`);
 assert.match(view,/提前 5 分钟/);
 assert.match(view,/近 4 次成功/);
 assert.match(view,/确认应用建议/);
 assert.match(view,/&lt;vault&gt;/);
 assert.match(view,/&lt;expr&gt;/);
 const refused=run('staggerHTML({...suggestion,Token:"",Reason:"需要核对<时间>"})');
 assert.doesNotMatch(refused,/确认应用建议/);
 assert.match(refused,/需要核对&lt;时间&gt;/);
});
test("task calendar shows load, pagination, estimates and role limits",()=>{
 const {run,html}=consoleUI();
 run(`page="jobs";render();const slots=Array.from({length:31},(_,i)=>({Task:"<job>"+i,Kind:"backup",Start:1800000000,Seconds:60,Samples:0,Target:"",Maintenance:"",Conflict:i===0?"主队列重叠":"",Peer:"<peer>"}));
 const view={hour:null,index:0,filter:"all",report:{Days:7,At:1800000000,Until:1800604800,Entries:slots,OnPublish:[{Task:"copy",Target:"<dest>"}],Truncated:true,Concurrency:2}}`);
 assert.match(html(),/任务日历与资源冲突/);
 const detail=run("taskCalendarHTML(view)");
 assert.match(detail,/只分析最早的 5000/);
 assert.match(detail,/&lt;peer&gt;/);
 assert.match(detail,/&lt;dest&gt;/);
 assert.match(detail,/默认估算/);
 assert.match(detail,/下一页/);
 assert.match(run('view.index=1;taskCalendarHTML(view)'),/&lt;job&gt;30/);
 assert.doesNotMatch(run('view.index=0;view.filter="conflict";taskCalendarHTML(view)'),/&lt;job&gt;1/);
 assert.match(run('view.hour=(taskHour(slots[0])+1)%24;taskCalendarHTML(view)'),/没有匹配/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/任务日历与资源冲突/);
});
test("maintenance agenda separates scheduled and conditional impacts",()=>{
 const {run,html}=consoleUI();
 run(`page="diagnostics";data.diagnostics={Checks:[],Schedule:{At:100,Policy:{LocalMinutes:30,Failures:1},Objects:[],
 Groups:[{Name:"<night>",WindowStart:200,WindowEnd:300,Window:{LeadMinutes:10},Members:[],Minutes:0}]}};render()`);
 assert.match(html(),/维护日历/);
 assert.match(html(),/维护预告 · &lt;night&gt;/);
 const agenda=run(`calendarHTML({Days:30,At:100,Entries:[{Group:"id",Name:"<night>",Start:200,End:300,Overlaps:2,
 Window:{LeadMinutes:10},Impacts:[{Task:"<job>",Type:"backup",First:250},{Task:"copy",Type:"copy",Target:"<vault>",First:0}]}]})`);
 assert.match(agenda,/1 项计划冲突/);
 assert.match(agenda,/1 项可能受影响/);
 assert.match(agenda,/与 2 个窗口重叠/);
 assert.match(agenda,/&lt;vault&gt;/);
 assert.match(agenda,/&lt;job&gt;/);
 assert.match(agenda,/已进入提醒时段/);
 assert.match(run('calendarHTML({Days:7,Entries:[]})'),/没有维护计划/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/维护日历|维护预告/);
});
test("recurring maintenance scope and dates",()=>{
 const {run,html}=consoleUI();
 run(`page="diagnostics";data.diagnostics={Checks:[],Schedule:{At:1100,Policy:{LocalMinutes:30,ConnectionMinutes:0,Failures:1,KeepDays:0},
 Objects:[],Groups:[{ID:"g",Name:"每周升级",Start:100,End:300,WindowStart:1000,WindowEnd:1200,Minutes:60,Members:[],
 Window:{Repeat:"weekly",Zone:"Asia/Shanghai",Backups:true,Copies:false,Drills:true}}]}};render();
 const g=data.diagnostics.Schedule.Groups[0];
 const fields={Name:{value:"demo"},Mode:{value:"manual"},Minutes:{value:""},Start:{value:"2026-01-30T23:00"},End:{value:"2026-01-31T00:00"},
 Repeat:{value:"monthly"},Backups:{checked:false},Copies:{checked:true},Drills:{checked:true}};
 const draft={elements:fields,querySelectorAll(){return [{value:"m"}]}};`);
 assert.match(html(),/维护中/);
 assert.match(html(),/暂停巡检与巡检通知、来源备份、恢复演练/);
 assert.match(run("groupForm(data.diagnostics.Schedule,g)"),/Asia\/Shanghai/);
 assert.deepEqual(JSON.parse(run("JSON.stringify(groupValues(draft,g).Window)")),
 {Repeat:"monthly",Zone:"Asia/Shanghai",Backups:false,Copies:true,Drills:true});
 assert.throws(()=>run('fields.End.value="2026-03-01T01:00";groupValues(draft,g)'),/28 天/);
 assert.equal(run('fields.Start.value="";fields.End.value="";groupValues(draft,g).Window'),undefined);
});
test("diagnostic policy, due times, pending checks and roles",()=>{
 const {run,html}=consoleUI();
 run(`page="diagnostics";data.diagnostics={Checks:[],Progress:{Mode:"auto-connections",Started:1,Ended:3},
 Schedule:{Policy:{LocalMinutes:20,ConnectionMinutes:30,Failures:3,KeepDays:90},Token:"old",NextLocal:200,NextConnections:210,Pending:[{name:"<server>",failures:"2"}]}};render()`);
 assert.match(html(),/自动本机与连接巡检/);
 assert.match(html(),/设置巡检策略/);
 assert.match(html(),/连接每 30 分钟/);
 assert.match(html(),/下次检查连接/);
 assert.match(html(),/历史保留 90 天/);
 assert.match(html(),/&lt;server&gt;（连续失败 2 次）/);
 assert.throws(()=>run('diagnosticPolicyValues({LocalMinutes:{value:"30"},ConnectionMinutes:{value:"1"},Failures:{value:"2"},KeepDays:{value:"0"}})'),/最少 15 分钟/);
 assert.throws(()=>run('diagnosticPolicyValues({LocalMinutes:{value:"5.5"}})'),/整数/);
 run('data.diagnostics.Progress.Running=true;render()');
 assert.doesNotMatch(html(),/设置巡检策略/);
 run('data.me.Role="operator";data.diagnostics.Progress.Running=false;render()');
 assert.doesNotMatch(html(),/设置巡检策略|下次检查连接|等待复查/);
});
test("diagnostic history paging, changes, alert links and admin-only visibility",async()=>{
 const {run,html}=consoleUI();
 run(`page="diagnostics";data.diagnostics={Checks:[],History:[{id:"16",mode:"connections",actor:"<admin>",started:"4",ended:"5",total:"9",failed:"0",changed:"1",recovered:"1"}],Next:"7"};render()`);
 assert.match(html(),/巡检历史/);
 assert.match(html(),/其中恢复 1 项/);
 assert.match(html(),/&lt;admin&gt;/);
 assert.match(html(),/下一页/);
 await run('refresh=async()=>render();diagnosticCommand("diagnostic-next","7")');
 assert.equal(run("historyPath()"),"dashboard?diagnostics=1&before=7");
 assert.match(html(),/上一页/);
 await run('diagnosticCommand("diagnostic-prev","")');
 assert.equal(run("historyPath()"),"dashboard?diagnostics=1");
 await run(`dialog.showModal=()=>{};api=async path=>[{group:"source",name:"<host>",state:"ok",previous:"failed",message:path},{group:"system",name:"rsync",state:"failed",message:"<err>"}];diagnosticCommand("diagnostic-detail","16")`);
 const detail=run('$("#detail").innerHTML');
 assert.match(detail,/diagnostics\/16/);
 assert.match(detail,/已恢复/);
 assert.match(detail,/首次检查/);
 assert.match(detail,/&lt;host&gt;/);
 assert.match(detail,/&lt;err&gt;/);
 assert.match(run('noticeKind("diagnostic-target-abc")'),/目标池巡检 · abc/);
 assert.match(run('riskAction({area:"diagnostic"})'),/查看巡检/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/巡检历史|查看对比|&lt;admin&gt;/);
});
test("delivery risk jumps to actionable failures and resets cursors on range change",async()=>{
 const {run,html}=consoleUI();
 run('refresh=async()=>render();data.channels={};data.incidents=[];data.outbox=[];data.nextNotice="52"');
 assert.match(run('riskAction({area:"delivery"})'),/risk-delivery/);
 await run('riskCommand("risk-delivery","")');
 assert.equal(run("historyPath()"),"dashboard?noticeState=failed");
 assert.match(html(),/返回风险中心/);
 await run('noticeHistoryCommand("notice-next")');
 assert.equal(run("historyPath()"),"dashboard?noticeState=failed&noticeBefore=52");
 await run('noticeHistoryCommand("notice-range","all")');
 assert.equal(run("historyPath()"),"dashboard?noticeState=all");
 assert.doesNotMatch(html(),/上一页/);
});
test("notification history distinguishes retries, interrupted attempts and legacy counts",()=>{
 const {run}=consoleUI();
 const html=run(`noticeAttemptsHTML({notice:{id:"<id>",route:"<hook>",job:"docs",event:"raised",state:"succeeded",attempts:"4"},attempts:[
 {attempt:"4",started:"300",ended:"301",state:"succeeded",detail:"HTTP 202"},
 {attempt:"3",started:"200",state:"interrupted"},
 {attempt:"2",started:"100",ended:"101",state:"failed",detail:"<bad>",due:"160"}]})`);
 assert.match(html,/HTTP 202/);
 assert.match(html,/已中断/);
 assert.match(html,/升级前/);
 assert.match(html,/&lt;bad&gt;/);
 assert.doesNotMatch(html,/<hook>|<id>|<bad>/);
});
test("reminder settings, quiet hours, delivery labels and roles",()=>{
 const {run,html,nav}=consoleUI();
 run(`page="notices";data.incidents=[];data.channels={hook:"webhook"};data.reminders={Policy:{UnclaimedMinutes:10,EscalateMinutes:60,RepeatMinutes:15,QuietStart:"22:00",QuietEnd:"07:00",Zone:"Asia/Shanghai"},Quiet:true};
 data.outbox=["reminder","escalated","raised"].map(event=>({route:"hook",job:"docs",event,kind:"backup",created:"5",state:"queued",due:"8",attempts:"1",detail:"<result>"}));render()`);
 assert.match(html(),/设置提醒策略/);
 assert.match(html(),/当前静默/);
 assert.match(html(),/持续故障升级/);
 assert.match(html(),/无人认领提醒/);
 assert.match(html(),/&lt;result&gt;/);
 assert.equal(html().match(/静默中/g).length,2);
 assert.equal(html().match(/下次尝试/g).length,1);
 run('const fields=Object.fromEntries(Object.entries(data.reminders.Policy).map(([k,v])=>[k,{value:String(v)}]))');
 assert.equal(run('reminderValues(fields).RepeatMinutes'),15);
 assert.throws(()=>run('fields.UnclaimedMinutes.value="70";reminderValues(fields)'),/升级时限/);
 assert.throws(()=>run('fields.UnclaimedMinutes.value="10";fields.QuietEnd.value="";reminderValues(fields)'),/静默时间/);
 assert.match(run('reminderSummary({Policy:{}})'),/已关闭/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(nav(),/告警通知/);
 assert.doesNotMatch(html(),/设置提醒策略/);
});
test("incident-linked notifications keep paging and retry actions separate",()=>{
 const {run}=consoleUI();
 const html=run(`incidentNoticeHTML("42","123",{notices:[{id:"abc",route:"<hook>",event:"resolved",state:"failed",detail:"<detail>"}],next:"15"})`);
 assert.match(html,/最新通知/);
 assert.match(html,/data-id="42\/15"/);
 assert.match(html,/incident-attempts/);
 assert.match(html,/恢复/);
 assert.doesNotMatch(html,/<hook>|<detail>|notice-retry/);
 assert.match(run('incidentNoticeHTML("42","",{notices:[]})'),/没有外部投递记录/);
});
test("incident history, claim and notes preserve permissions and escaping",async()=>{
 const {run,html,nav}=consoleUI();
 run(`const item={id:"11",name:"<name>",kind:"backup",opened:"168",status:"pending",elapsed:"90061",ack:"",notes:"0"};
 data.incidentHistory=[item];data.nextIncident="11";page="incidents";incidentQuery="status=pending";render()`);
 assert.match(nav(),/告警历史/);
 assert.match(html(),/1 天 1 小时 1 分 1 秒/);
 assert.match(html(),/&lt;name&gt;/);
 assert.match(html(),/下一页/);
 assert.match(run('incidentHTML({Incident:item,Events:[]},false)'),/认领并处理/);
 run('refreshHistory=async()=>{}');
 await run('incidentCommand("incident-next")');
 assert.equal(run('historyPath()'),"dashboard?status=pending&incidents=1&before=11");
 await run('incidentCommand("clearFilters")');
 assert.equal(run('historyPath()'),"dashboard?incidents=1&before=");
 run('Object.assign(item,{status:"abandoned",ack:"<boss>"})');
 const content=run('incidentHTML({Incident:item,Events:[{action:"note",actor:"<ops>",body:"<script>"}]},false)');
 assert.match(content,/放弃时间 未记录/);
 assert.match(content,/复盘备注/);
 assert.match(content,/&lt;script&gt;/);
 assert.doesNotMatch(content,/<script>|<ops>|<boss>/);
 assert.equal(run('incidentDuration(item)'),"—");
 run('data.me.Role="auditor";render()');
 assert.doesNotMatch(nav(),/告警历史/);
});
test("risk center filters, paginates and keeps task drill-down scoped",async()=>{
 const {run,html}=consoleUI();
 run(`refresh=async()=>{};data.jobs.push({id:"second",name:"elsewhere",due:"0"});
 data.health={Unacked:204,Active:230,Risks:[{area:"backup",job:"first",name:"<demo>",level:"critical",message:"<bad>"},
 ...Array.from({length:21},(_,i)=>({area:"drill",job:"first",name:"demo",level:"review",location:"<vault>",message:"drill-"+i}))]}; render()`);
 assert.equal(run("historyPath()"),"dashboard?health=1");
 assert.match(html(),/当前风险 · 22 项/);
 assert.match(html(),/待确认告警 · 204/);
 assert.match(html(),/230/);
 assert.match(html(),/尚未配置副本/);
 assert.match(html(),/&lt;bad&gt;/);
 assert.doesNotMatch(html(),/drill-20/);
 await run('riskCommand("risk-area","drill")');
 assert.match(html(),/第 1 \/ 2 页/);
 assert.match(html(),/&lt;vault&gt;/);
 assert.doesNotMatch(html(),/&lt;bad&gt;/);
 await run('riskCommand("risk-next","")');
 assert.match(html(),/drill-20/);
 await run('riskCommand("risk-level","critical")');
 assert.match(html(),/没有风险项/);
 await run('riskCommand("risk-copy","first")');
 assert.equal(run("historyPath()"),"dashboard?copyJob=first");
 await run('riskCommand("risk-job","first")');
 assert.match(html(),/返回风险中心/);
 assert.doesNotMatch(html(),/elsewhere/);
 run('data.drillPlans=[{job:"first",days:"0"},{job:"second",days:"0"}];data.drills=[]');
 await run('riskCommand("risk-drill","first")');
 assert.doesNotMatch(html(),/elsewhere/);
 assert.match(html(),/立即演练/);
});
test("copy risk links scope the plan and history to one target, including pagination",async()=>{
 const {run,html}=consoleUI();
 run(`refresh=async()=>{render()};data.replicas=["vault","mirror"].map(target=>({job:"first",target,enabled:"1"}));
 data.copies=data.replicas.map((r,i)=>({...r,id:String(i+1),state:"failed"}));data.nextCopy="123"`);
 for(const area of ["replica","storage"])assert.match(run(`riskAction({area:"${area}",job:"first",location:"vault"})`),/data-id="first:vault"/);
 await run('riskCommand("risk-copy","first:vault")');
 assert.equal(run("historyPath()"),"dashboard?copyJob=first&copyTarget=vault");
 assert.match(html(),/查看同任务全部目标/);
 assert.doesNotMatch(html(),/mirror/);
 await run('copyHistoryCommand("copy-range","failed")');
 assert.match(html(),/第 1 页/);
 await run('copyHistoryCommand("copy-next")');
 assert.equal(run("historyPath()"),"dashboard?copyJob=first&copyTarget=vault&copyState=failed&copyBefore=123");
 assert.match(html(),/上一页/);
 await run('copyHistoryCommand("copy-prev")');
 assert.doesNotMatch(run("historyPath()"),/copyBefore/);
 await run('copyHistoryCommand("copy-next");copyHistoryCommand("copy-range","all")');
 assert.equal(run("historyPath()"),"dashboard?copyJob=first&copyTarget=vault&copyState=all");
 await run('riskCommand("risk-copy","first")');
 assert.equal(run("historyPath()"),"dashboard?copyJob=first");
 assert.match(html(),/mirror/);
 assert.doesNotMatch(html(),/查看同任务全部目标/);
});
test("risk center visibility respects roles and unavailable data",()=>{
 const {run,html,nav}=consoleUI();
 run('data.me.Role="operator";page="home";render()');
 assert.match(html(),/正在读取健康数据/);
 run('data.health={Active:0,Risks:[]};render()');
 assert.match(nav(),/风险中心/);
 assert.doesNotMatch(html(),/通知投递|待确认告警/);
 run('data.me.Role="restorer";page="risks";render()');
 assert.doesNotMatch(nav(),/风险中心/);
 assert.doesNotMatch(html(),/当前风险|待确认告警/);
});
test("replica health distinguishes missing, stale and mismatching versions",async()=>{
 const {run,html}=consoleUI();
 run(`page="copies";data.replicas=[
 {job:"first",id:"r",target:"<vault>",name:"demo",enabled:"1",sourceOrigin:"abc",gap:"未复制",lag:"等待超时",oldest:"1",lagDeadline:"90",pending:"2",bytes:"123"},
 {job:"first",id:"b",target:"second",enabled:"1",sourceOrigin:"abc",latestOrigin:"abc",sourceState:"succeeded",pending:"0",bytes:"0"}
 ];render()`);
 assert.match(html(),/仅看时效与一致性异常 · 1/);
 assert.match(html(),/最新版本已读回通过/);
 assert.match(html(),/补复制最新版本/);
 assert.match(html(),/积压截止/);
 assert.equal(run('noticeKind("replica-gap-r")'),"最新版本未复制 · &lt;vault&gt;");
 run('focusList="replica-alert";data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/second|补复制最新版本|副本时效/);
 run('data.me.Role="admin";data.replicas[0].mismatch="<a>";data.replicas[0].difference="记录异常";render()');
 assert.match(html(),/异常源版本 &lt;a&gt;/);
 const calls=await run(`(async()=>{
  const calls=[];
  api=async(...args)=>calls.push(args);
  refresh=async()=>{};toast=()=>{};
  globalThis.confirm=()=>false;
  await replicaCatchUp(data.replicas[0]);
  globalThis.confirm=()=>true;
  await replicaCatchUp(data.replicas[0]);
  return JSON.stringify(calls)
 })()`);
 assert.deepEqual(JSON.parse(calls),[["replicas/r/catch-up","POST",{Origin:"abc"}]]);
});
test("replica budgets, free space freshness and non-destructive forecast",()=>{
 const {run,html}=consoleUI();
 run(`page="copies";data.replicas=[{job:"first",target:"vault",id:"r",enabled:"1",warnMiB:"1",used:"1048576",pending:"0",bytes:"0"}];render()`);
 assert.match(html(),/保留与预警/);
 assert.match(html(),/已达预警值/);
 run('data.me.Role="operator";render()');
 assert.doesNotMatch(html(),/保留与预警/);
 assert.match(run('targetSpace({free:"10",total:"100",selectable:"true"})'),/不超过 10%/);
 assert.doesNotMatch(run('targetSpace({free:"10",total:"100",selectable:"false"})'),/不超过 10%/);
 assert.equal(run('targetSpace({})'),"未报告");
 const preview=run('replicaForecast({Mode:"GOVERNANCE",Used:4096,Policy:{WarnMiB:0},Pending:0,Candidates:0,CandidateBytes:0,Versions:[{Origin:"<x>",Bytes:4096,Reason:"对象锁期限未知"}]})');
 assert.match(preview,/不会删除副本/);
 assert.match(preview,/对象锁期限未知/);
 assert.match(preview,/&lt;x&gt;/);
});

test("malformed replica sizes stay unknown in copy and retention details",()=>{
 const {run}=consoleUI();
 for(const value of ["-1","1.5","unknown","",null]){
  const detail=run(`copyDetailHTML({copy:{bytes:${JSON.stringify(value)},state:"succeeded",unavailable:"副本版本、摘要或字节数异常"},attempts:[]})`);
  assert.match(detail,/逻辑大小 未知/);
  assert.match(detail,/暂不可用于演练/);
 }
 run('const invalidView={Driver:"local",Used:11,Policy:{WarnMiB:0},Pending:0,Candidates:0,CandidateBytes:0,Versions:[{Bytes:-1,Reason:"字节数异常"}]}');
 for(const render of ["replicaForecast(invalidView)","cleanupTable(invalidView,true)"]){
  const html=run(render);
  assert.match(html,/未知/);
  assert.doesNotMatch(html,/NaN|申请清理/);
 }
 assert.equal(run('size("0")'),"0 B");
 assert.equal(run('size(4096)'),"4.0 KiB");
});

test("replica lock dates distinguish complete protection from the cleanup bound",()=>{
 const {run}=consoleUI();
 const early=run("when(1800000000)"),late=run("when(1800086400)");
 const dates=run('replicaLockDates({ProtectedUntil:1800000000,LockedThrough:1800086400},"COMPLIANCE")');
 assert.ok(dates.includes("整份 "+early));
 assert.ok(dates.includes("最晚记录 "+late));
 const old=run('replicaLockDates({LockedThrough:1800086400},"COMPLIANCE")');
 assert.ok(old.includes("未知，请复核")&&old.includes("最晚记录 "+late));
 assert.equal(run('replicaLockDates({ProtectedUntil:1800000000,LockedThrough:1800000000},"GOVERNANCE")'),"整份 "+early);
 assert.equal(run('replicaLockDates({},"")'),"—");
});

function delayedPrimaryRetention(){
 const {run}=consoleUI();
 run(`page="jobs";data.me.CSRF="active";data.jobs.push({id:"other",name:"另一任务"});
  dialog.showModal=()=>{dialog.open=true};dialog.close=()=>{dialog.open=false};
  const calls=[],title=()=>$("dialog h2").textContent;
  const view={Policy:{...retainDefaults,Enabled:true,Zone:"UTC"},Token:"initial",Versions:[],LogicalBytes:0};
  api=(path,method,body)=>new Promise((resolve,reject)=>calls.push({path,body,resolve,reject}));
  refresh=async()=>{};toast=()=>{};
  const form=$("#policy"),preview=$("#preview");
  form.isConnected=true;form.elements.mode={value:"on"};
  for(const [key,value] of Object.entries(retainDefaults))form.elements[key]={value:String(value)};
  const submit=()=>form.onsubmit({preventDefault(){}});
  const save=()=>$("#apply").onclick({target:$("#apply")});`);
 return run;
}
test("primary retention distinguishes the saved zone from a changed schedule",async()=>{
 const run=delayedPrimaryRetention();
 await run('const opened=retention("first");calls[0].resolve({...view,ScheduleZone:"Asia/Shanghai"});opened');
 assert.match(run('$("#policyZoneChange").textContent'),/任务时区已改为 Asia\/Shanghai/);
 assert.match(run("preview.innerHTML"),/当前策略 · UTC/);
 assert.doesNotMatch(run("preview.innerHTML"),/id="apply"/);
 await run('const changed=submit();calls[1].resolve({...view,ScheduleZone:"Europe/Berlin",Policy:{...view.Policy,Zone:"Europe/Berlin"},Token:"updated"});changed');
 assert.match(run("preview.innerHTML"),/变更预览 · Europe\/Berlin/);
 assert.match(run('$("#policyZoneChange").textContent'),/任务时区已改为 Europe\/Berlin/);
 assert.match(run("preview.innerHTML"),/id="apply"/);
 await run('const saving=save();calls[2].resolve({id:"first"});saving');
 assert.equal(run("calls[2].body.Policy.Zone"),"Europe/Berlin");
 assert.equal(run("calls[2].body.Token"),"updated");
});

test("primary retention opens only the latest task in the original page and session",async()=>{
 const run=delayedPrimaryRetention();
 await run('const old=retention("first"),latest=retention("other");calls[1].resolve(view);latest');
 await run("calls[0].resolve(view);old");
 assert.equal(run("title()"),"版本保留 · 另一任务");
 await run('dialog.close();const moved=retention("first");page="home";calls[2].resolve(view);moved');
 assert.ok(!run("dialog.open"));
 await run('const expired=retention("first");data.me.CSRF="changed";calls[3].resolve(view);expired');
 assert.ok(!run("dialog.open"));
});
test("late primary retention saves cannot dismiss a new dialog or replace its error",async()=>{
 for(const result of ['resolve({id:"first"})','reject(Error("旧请求"))']){
  const run=delayedPrimaryRetention();
  await run('const opened=retention("first");calls[0].resolve(view);opened');
  run('const saving=save();dialog.close();form.isConnected=false;show("另一操作","");$("#dialogError").textContent="当前提示"');
  await run("calls[1]."+result+";saving");
  assert.ok(run("dialog.open"));
  assert.equal(run('$("#dialogError").textContent'),"当前提示");
 }
});
test("primary retention discards stale preview errors and saves the latest admin policy",async()=>{
 const run=delayedPrimaryRetention();
 await run('page="home";const opened=retention("first");calls[0].resolve(view);opened');
 await run(`const earlier=submit();form.elements.Recent.value="12";form.oninput();
  const latest=submit();calls[2].resolve({...view,Policy:calls[2].body.Policy,Token:"current"});latest`);
 await run('calls[1].reject(Error("旧预览"));earlier');
 assert.equal(run('$("#dialogError").textContent'),"");
 await run('const saving=save();calls[3].resolve({id:"first"});saving');
 assert.equal(run("calls[3].path"),"jobs/first/retention");
 assert.equal(run("calls[3].body.Policy.Recent"),12);
 assert.equal(run("calls[3].body.Token"),"current");
 assert.ok(!run("dialog.open"));
});
test("primary retention prevents duplicate saves and requires another preview after a rejection",async()=>{
 const run=delayedPrimaryRetention();
 await run('const opened=retention("first");calls[0].resolve(view);opened');
 await run('const saving=save();save();submit();calls[1].reject(Error("请重新预览"));saving');
 assert.equal(run("calls.length"),2);
 assert.equal(run("preview.innerHTML"),"");
 assert.equal(run('$("#dialogError").textContent'),"请重新预览");
 assert.equal(run("form.inert"),false);
 await run('const retry=submit();calls[2].resolve(view);retry');
 assert.match(run("preview.innerHTML"),/id="apply"/);
 assert.equal(run("calls[2].body.Token"),undefined);
});
test("primary retention lets an operator preview without a save action",async()=>{
 const run=delayedPrimaryRetention();
 await run('data.me.Role="operator";const opened=retention("first");calls[0].resolve(view);opened');
 assert.doesNotMatch(run("preview.innerHTML"),/id="apply"/);
 await run("const changed=submit();calls[1].resolve(view);changed");
 assert.match(run("preview.innerHTML"),/逻辑大小/);
 assert.doesNotMatch(run("preview.innerHTML"),/id="apply"/);
 assert.equal(run("calls[1].body.Token"),undefined);
});

function delayedReplicaRetention(){
 const {run}=consoleUI();
 run(`page="copies";data.me.CSRF="active";
  data.replicas=["a","b"].map(id=>({id,name:"任务"+id,target:"vault",enabled:"1"}));
  dialog.showModal=()=>{dialog.open=true};dialog.close=()=>{dialog.open=false};
  const calls=[],pending={},title=()=>$("dialog h2").textContent;
  const view={Target:"vault",Driver:"local",Policy:{Recent:2,Days:5,WarnMiB:0},Token:"preview",
    Versions:[{Origin:"old",Candidate:true,Keeper:"new"},{Origin:"pending",Cleanup:"waiting",Ticket:"ticket"}]};
  api=async(path,method,body)=>{
   calls.push({path,body});
   if(path.endsWith("/retention"))return new Promise((resolve,reject)=>pending[path.split("/")[1]]={resolve,reject});
  };
  refresh=async()=>{};toast=()=>{};
  const policyForm=$("#replicaRetention"),values={Enabled:"yes",Recent:"2",Days:"5",WarnMiB:"0"};
  Object.assign(policyForm,{isConnected:true,querySelector:()=>({}),querySelectorAll:()=>[]});
  globalThis.FormData=class{get(key){return values[key]}};
  Object.assign($("#cleanupConfirm"),{isConnected:true,querySelector:()=>({}),elements:{Name:{value:"old"},Reason:{value:"容量"}}});
  const choose=i=>$("#cleanupList").onclick({target:{closest:()=>({dataset:{cleanup:i}})}});
  const submit=form=>form.onsubmit({preventDefault(){}});`);
 return run;
}
test("late retention preview cannot replace another task's cleanup confirmation",async()=>{
 for(const cancel of [false,true]){
  const run=delayedReplicaRetention();
  await run('const earlier=replicaRetentionEditor("a"),latest=cleanupList("b");pending.b.resolve(view);latest');
  run(cancel?"choose(1)":"choose(0)");
  await run("pending.a.resolve(view);earlier");
  assert.equal(run("title()"),"安全清理 · 任务b → vault");
  await run('submit($("#cleanupConfirm"))');
  assert.deepEqual(JSON.parse(run("JSON.stringify(calls.at(-1))")),cancel?
   {path:"replicas/b/cancel-cleanup",body:{Origin:"pending",Token:"ticket"}}:
   {path:"replicas/b/cleanup",body:{Origin:"old",Token:"preview",Name:"old",Reason:"容量"}});
 }
});
test("late cleanup list cannot open over newer retention rules or another page",async()=>{
 const run=delayedReplicaRetention();
 await run('const earlier=cleanupList("a"),latest=replicaRetentionEditor("b");pending.a.resolve(view);earlier');
 assert.ok(!run("dialog.open"));
 await run("pending.b.resolve(view);latest");
 assert.equal(run("title()"),"副本保留与预警 · 任务b → vault");
 await run('dialog.close();const old=cleanupList("a");page="home";pending.a.resolve(view);old');
 assert.ok(!run("dialog.open"));
});
test("retention ignores outdated session responses without hiding current errors",async()=>{
 const run=delayedReplicaRetention();
 await run('const old=cleanupList("a");data.me.CSRF="new";pending.a.resolve(view);old');
 assert.ok(!run("dialog.open"));
 await run('const stale=cleanupList("a"),latest=replicaRetentionEditor("b");pending.a.reject(Error("old request"));stale');
 await assert.rejects(run('pending.b.reject(Error("current request"));latest'),/current request/);
 assert.ok(!run("dialog.open"));
});
test("retention rule edits require a fresh preview before saving the selected task",async()=>{
 const run=delayedReplicaRetention();
 await run('const open=replicaRetentionEditor("b");pending.b.resolve(view);open');
 await run('const preview=submit(policyForm);pending.b.resolve(view);preview');
 await run('values.Days="12";policyForm.oninput();const revised=submit(policyForm);pending.b.resolve({...view,Token:"revised"});revised');
 assert.equal(run("calls.at(-1).body.Token"),undefined);
 await run('const save=submit(policyForm);pending.b.resolve({id:"b"});save');
 assert.deepEqual(JSON.parse(run("JSON.stringify(calls.at(-1))")),{path:"replicas/b/retention",body:{
  ReplicaPolicy:{Enabled:true,Recent:2,Days:12,WarnMiB:0},Token:"revised"
 }});
 assert.equal(run("dialog.open"),false);
});
test("cleanup works on saved local policies with explicit per-version withdrawal",()=>{
 const {run}=consoleUI();
 run('const cleanupView={Driver:"local",Versions:[{Origin:"<id>",Keeper:"<new>",Candidate:true,Detail:"<script>",Reason:"older",Bytes:1}]}');
 assert.match(run('cleanupTable(cleanupView,true)'),/申请清理/);
 assert.match(run('cleanupTable(cleanupView,true)'),/保留并复核 &lt;new&gt;/);
 assert.doesNotMatch(run('cleanupTable(cleanupView,true)'),/<script>|<id>|<new>/);
 assert.doesNotMatch(run('cleanupTable({...cleanupView,Driver:"s3"},true)'),/申请清理/);
 assert.doesNotMatch(run('cleanupTable({...cleanupView,Driver:"sftp"},true)'),/申请清理/);
 run('cleanupView.Versions[0].Cleanup="waiting"');
 assert.match(run('cleanupTable(cleanupView,false)'),/撤销申请/);
 run('cleanupView.Versions[0].Cleanup="blocked"');
 assert.match(run('cleanupTable(cleanupView,true)'),/清理已停止/);
 assert.match(run('cleanupTable(cleanupView,false)'),/撤销已停止的申请/);
 assert.doesNotMatch(run('cleanupTable(cleanupView,false)'),/>申请清理</);
 run('cleanupView.Versions[0].Cleanup="deleting"');
 assert.doesNotMatch(run('cleanupTable(cleanupView,true)'),/data-cleanup/);
});

test("retrying a committed cleanup shows its deadline without withdrawal",()=>{
 const {run}=consoleUI();
 run('const retryView={Driver:"nas",Versions:[{Origin:"old",Cleanup:"deleting",Due:1800000000,Detail:"<check>",Bytes:1}]}');
 assert.doesNotMatch(run('cleanupTable(retryView,true)'),/最早重试/);
 run('retryView.Versions[0].Retrying=true');
 const html=run('cleanupTable(retryView,false)');
 assert.ok(html.includes("最早重试 "+run("when(1800000000)")));
 assert.match(html,/&lt;check&gt;/);
 assert.doesNotMatch(html,/data-cleanup|<check>/);
});

test("batch picker groups schedules and excludes inspections and drills",()=>{
 const {run}=consoleUI();
 const html=run(`const s={Job:"j",Task:"<job>",Kind:"backup",Conflict:"risk"};
 const choices=batchChoices([s,s,{...s,Kind:"copy",Target:"<vault>"},{...s,Kind:"inspect"},{...s,Kind:"drill"}]);
 batchPickerHTML({choices})`);
 assert.equal(run("choices.length"),2);
 assert.equal(run("choices[0].risks"),2);
 assert.match(html,/&lt;vault&gt;/);
 assert.doesNotMatch(html,/<job>/);
 assert.doesNotMatch(run('batchPreviewHTML({Reason:"无建议"})'),/整批应用/);
});

test("batch review distinguishes missing samples, exports the visible report, hides repeat restore",async()=>{
 const {run}=consoleUI();
 const html=run(`const metrics={Task:"<task>",Metric:"<等待>",Before:{Created:2,Samples:2,MeanSeconds:8},After:{Created:1,Samples:1,MeanSeconds:0}};
 const review={ID:"5",Applied:20,Restored:40,Actor:"<actor>",Batch:{Items:[]},Outcomes:[metrics,{...metrics,After:{Created:1,Samples:0,MeanSeconds:0}}]};
 batchReportHTML(review,"")`);
 assert.match(html,/缩短 8 秒/);
 assert.match(html,/样本不足/);
 assert.match(html,/&lt;actor&gt;/);
 assert.doesNotMatch(html,/恢复原计划|<等待>|<task>/);
 await run(`page="jobs";dialog.open=true;taskCalendarView={review};
 let file,download;globalThis.URL={createObjectURL(b){file=b;return "blob:test"}};
 document.createElement=()=>({click(){download=this.download}});globalThis.setTimeout=()=>{};
 taskCalendarCommand("task-batch-export","")`);
 assert.equal(run("download"),"stagger-5.json");
 assert.equal(JSON.parse(await run("file.text()")).ID,"5");
});

test("historical coverage only offers missing versions and honors blocks",()=>{
 const {run}=consoleUI();
 const html=run(`const coverage={Target:"<vault>",Name:"<files>",Counts:{total:3,missing:1},Items:[
 {origin:"<version>",bytes:"500",state:"missing"},{origin:"ab",state:"abandoned"},{origin:"ok",state:"succeeded"}
 ]};coverageHTML(coverage,false)`);
 assert.match(html,/&lt;version&gt;/);
 assert.match(html,/&lt;vault&gt;/);
 assert.match(html,/已放弃/);
 assert.equal(html.match(/type="checkbox"/g).length,1);
 assert.doesNotMatch(run('coverageHTML({...coverage,Blocked:"暂停"},false)'),/checkbox|预览补复制/);
});

test("batch progress distinguishes a previous publication from current status",()=>{
 const {run}=consoleUI();
 const html=run(`backfillStatusHTML({Name:"job",Target:"vault",Actor:"<actor>",Published:1,Passed:0,Pending:1,Failed:1,Items:[
 {origin:"<v1>",state:"failed",phase:"<failed>"},{origin:"v2",state:"running",phase:"传输 72% · 72/100 B"}
 ]})`);
 assert.match(html,/曾发布 1 . 2 · 当前读回通过 0/);
 assert.match(html,/value="72"/);
 assert.match(html,/&lt;failed&gt;/);
 assert.doesNotMatch(html,/backfill-retry|<actor>/);
});

test("a delayed coverage response cannot open a dialog after leaving copies",async()=>{
 const {run}=consoleUI();
 await run(`page="copies";let resolveCoverage;api=()=>new Promise(r=>resolveCoverage=r);
 const opening=backfillCommand("backfill-open","r");page="home";resolveCoverage({});opening`);
 assert.ok(!run("dialog.open"));
});

test("replica restore escapes names, limits destination choices and suppresses busy submissions",()=>{
 const {run}=consoleUI();
 const html=run(`const point={name:"<job>",pool:"<pool>",id:"22",busy:"1"};
 archiveListHTML({Items:[point],Destinations:["<safe>"],Next:"9"},"<tag>","")`);
 assert.match(html,/&lt;safe&gt;/);
 assert.match(html,/更早副本/);
 assert.doesNotMatch(html,/<job>|<pool>|<tag>|archive-preview/);
 assert.doesNotMatch(run('data.destinations=[{type:"原服务器"}];archiveButtons()'),/archive-open/);
});

test("archive search, pagination and preview keep the chosen destination until the dialog closes",async()=>{
 const {run}=consoleUI();
 const detail=()=>run('$("#detail").innerHTML');
 await run(`page="versions";dialog.showModal=()=>dialog.open=true;
 const points={Destinations:["alpha","beta"],Items:[]},requests=[];
 api=async(path,method,body)=>{
  requests.push(path);
  if(body)return {Copy:"7",Destination:body.Target};
  return points;
 };
 archiveCommand("archive-open")`);
 await run('$("#archiveFind").value=" vault ";$("#archiveDest").value="beta";archiveCommand("archive-search")');
 assert.match(detail(),/value="beta" selected/);
 await run('archiveCommand("archive-next","10")');
 assert.equal(run("requests.at(-1)"),"archive-points?q=vault&before=10");
 assert.match(detail(),/value="beta" selected/);
 await run('archiveCommand("archive-preview","7")');
 assert.equal(run("archiveView.plan.Destination"),"beta");
 await run('$("#archiveDest").value=undefined;archiveCommand("archive-first")');
 assert.match(detail(),/value="beta" selected/);
 await run('points.Destinations=["alpha"];archiveCommand("archive-first")');
 assert.match(detail(),/原目标不可用，请重新选择/);
 const count=run("requests.length");
 await assert.rejects(run('$("#archiveDest").value="";archiveCommand("archive-preview","7")'),/请重新选择/);
 assert.equal(run("requests.length"),count);
 await run('stopArchiveView();dialog.open=false;archiveCommand("archive-open")');
 assert.doesNotMatch(detail(),/原目标不可用/);
});

test("pending archive searches keep the displayed cursor's filter and the latest destination",async()=>{
 const {run}=consoleUI();
 await run(`page="versions";dialog.open=true;archiveView={q:"old",seq:0};
 $("#archiveDest").value="alpha";$("#archiveFind").value="new";
 const requests=[],points={Destinations:["alpha","beta"],Items:[]};
 api=path=>new Promise(resolve=>requests.push({path,resolve}));
 const pending=archiveCommand("archive-search");
 const next=archiveCommand("archive-next","10");
 $("#archiveDest").value="beta";
 requests[1].resolve(points);next`);
 assert.equal(run("requests[1].path"),"archive-points?q=old&before=10");
 await run("requests[0].resolve(points);pending");
 assert.equal(run("archiveView.q"),"old");
 assert.match(run('$("#detail").innerHTML'),/value="beta" selected/);
});

for(const op of ["archive-preview","archive-files","archive-bases","archive-alternatives","archive-alt-preview","archive-alt-files","archive-alt-check","archive-retry","archive-alt-restore"]){
 test(op+" discards a response for the previous isolation destination",async()=>{
  const {run}=consoleUI();
  const pending=run(`page="versions";dialog.open=true;
   $("#detail").innerHTML="original";$("#archiveDest").value=$("#archiveRetryDest").value="alpha";
   const old={Copy:"7",Origin:"v7",Destination:"alpha"};
   archiveView={seq:0,alternatives:{list:{Copy:"6",Origin:"v7",Destinations:["alpha","beta"],Items:[]},paths:[]},
    report:{Run:{id:"7",copy:"7",origin:"v7",state:"failed"},RetryAvailable:true,Scope:null}};
   api=async path=>path.endsWith("/retry-preview")?{...old,RetryOf:"7"}:
    {...old,Current:old,Items:[],Reference:"6",Destinations:["alpha","beta"]};
   archiveCommand("${op}","7")`);
  run('$("#archiveDest").value=$("#archiveRetryDest").value="beta"');
  await pending;
  assert.equal(run('$("#detail").innerHTML'),"original");
  assert.match(run('$("#dialogError").textContent'),/目标已变化/);
  assert.equal(run("archiveView.plan||archiveView.files||archiveView.bases"),undefined);
 });
}
test("a late archive preview failure cannot overwrite a newer dialog",async()=>{
 const {run}=consoleUI();
 const first=run(`page="versions";dialog.open=true;archiveView={seq:0};
  $("#archiveDest").value="alpha";
  let fail;
  api=()=>new Promise((_,reject)=>fail=reject);
  document.click({target:{closest:()=>({dataset:{do:"archive-preview",id:"7"}})}})`);
 await run('api=async()=>({Copy:"8",Destination:"alpha"});archiveCommand("archive-preview","8")');
 run('$("#dialogError").textContent="new preview";fail(Error("old failure"))');
 await first;
 assert.equal(run('$("#dialogError").textContent'),"new preview");
 assert.equal(run("archiveView.plan.Copy"),"8");
});
test("recovering a deleted archive path requires the chosen base and comparison pair",async()=>{
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;archiveView={seq:0,files:{copy:"9",dest:"safe",current:{Origin:"v9"},
  base:{id:"7",origin:"v7"},chosen:new Set(["old"]) }};
 const scope={Paths:["old"],ComparedWith:"v9",Changes:["deleted"]};
 const plan={Copy:"7",Origin:"v7",Destination:"safe",Scope:scope};`);
 for(const mismatch of ['Copy:"9"','Origin:"v8"','Destination:"other"','Scope:null',
  'Scope:{...scope,ComparedWith:"v8"}','Scope:{...scope,Paths:["other"]}']){
  await assert.rejects(run(`api=async()=>({...plan,${mismatch}});archiveCommand("archive-selection")`),/已变化/);
  assert.equal(run("archiveView.plan"),undefined);
 }
 await run('api=async()=>plan;archiveCommand("archive-selection")');
 assert.equal(run("archiveView.plan.Copy"),"7");
 assert.match(run('$("#detail").innerHTML'),/对比版本 v9 · 从基准版本找回/);
});

test("whole and alternate archive previews check destination, copy and scope",async()=>{
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;$("#archiveDest").value="safe";
 archiveView={seq:0,alternatives:{list:{Copy:"7",Origin:"v7"},paths:["old"]}};
 const plan={Copy:"8",Origin:"v7",Destination:"safe"};`);
 for(const mismatch of ['Copy:"9"','Destination:"other"','Scope:{Paths:["wrong"]}']){
  await assert.rejects(run(`api=async()=>({...plan,${mismatch}});archiveCommand("archive-preview","8")`),/已变化/);
  await assert.rejects(run(`api=async()=>({...plan,Reference:"7",Scope:{Paths:["old"]},${mismatch}});archiveCommand("archive-alt-preview","8")`),/已变化/);
  assert.equal(run("archiveView.plan"),undefined);
 }
});

test("replica restore history shows progress but only queued items offer cancel",()=>{
 const {run}=consoleUI();
 const html=run(`archiveHistoryHTML({Items:[{id:"x",state:"running",phase:"恢复并读回文件 35% · 35/100 B"},
 {id:"y",state:"queued"},{id:"z",state:"partial",phase:"<note>",warnings:"1"}]},"")`);
 assert.match(html,/value="35"/);
 assert.equal(html.match(/archive-cancel/g).length,1);
 assert.match(html,/&lt;note&gt;/);
 assert.match(html,/部分完成/);
});

test("replica results retain legacy warning counts and only report published entries after completion",()=>{
 const {run}=consoleUI();
 const legacy=run(`archiveReportHTML({Run:{id:"old",state:"partial",restored:"4",warnings:"2"},Result:null})`);
 assert.match(legacy,/部分完成/);
 assert.match(legacy,/已恢复 4 项 · 提示 2 条/);
 assert.match(legacy,/此记录没有读回统计/);
 const detail=run(`archiveReportHTML({Run:{state:"partial",restored:"4",warnings:"2"},Result:{VerifiedFiles:4,VerifiedBytes:17,Notes:null}})`);
 assert.match(detail,/读回通过 4 个文件/);
 assert.match(detail,/提示 2 条/);
 const pending=run(`archiveHistoryHTML({Items:["queued","running","failed","interrupted","stopped","canceled"].map(state=>({state,restored:"0",warnings:"0"}))})`);
 assert.doesNotMatch(pending,/已恢复 0 项/);
 assert.match(pending,/已中断/);
 assert.match(pending,/已取消/);
 assert.match(run(`archiveHistoryHTML({Items:[{state:"succeeded",restored:"8",warnings:"0"}]})`),/已恢复 8 项 · 提示 0 条/);
});

test("archive file selection escapes names and preserves selection between pages",()=>{
 const {run}=consoleUI();
 const view=run(`archiveFilesHTML({dir:"<dir>",query:"",offset:100,dest:"<dest>",chosen:new Set(["<selected>"]),page:{Next:200,Hidden:2,Items:[{Path:"a/<name>",Kind:"file",Modified:1},{Path:"a/<folder>",Kind:"dir",Modified:1}]}})`);
 assert.match(view,/下一页/);assert.match(view,/上一页/);
 assert.match(view,/&lt;selected&gt;/);
 assert.match(view,/非 UTF-8/);
 assert.doesNotMatch(view,/<dest>|<name>|<folder>/);
});
test("archive result exports the reviewed paths and verified counts",async()=>{
 const {run}=consoleUI();
 const view=run(`const report={Run:{id:"test",state:"partial",phase:"完成",warnings:1},Scope:{Paths:["<x>"],Files:1,Bytes:5,Entries:2},Result:{VerifiedFiles:1,VerifiedBytes:5,Notes:["<warning>"]}};
 archiveReportHTML(report,"")`);
 assert.match(view,/&lt;warning&gt;/);assert.match(view,/&lt;x&gt;/);
 await run(`page="versions";dialog.open=true;archiveView={report,seq:0};
 let file,download;globalThis.URL={createObjectURL(b){file=b;return "blob:test"}};
 document.createElement=()=>({click(){download=this.download}});globalThis.setTimeout=()=>{};
 archiveCommand("archive-export","")`);
 assert.equal(run("download"),"archive-restore-test.json");
 assert.equal(JSON.parse(await run("file.text()")).Result.VerifiedBytes,5);
});

test("archive comparison offers previous regular files and deleted paths and protects HTML",()=>{
 const {run}=consoleUI();
 const view=run(`const before={Bytes:10,Modified:0,Kind:"file"};
 archiveDiffHTML({current:{Origin:"<new>",Pool:"n"},base:{origin:"<old>",pool:"o"},query:"<tag>",dest:"<target>",offset:0,chosen:new Set(),page:{Next:100,Counts:{deleted:2},Items:[
 {Path:"<gone>",Change:"deleted",Before:before},{Path:"link",Change:"deleted",Before:{...before,Kind:"link"}},
 {Path:"existing",Change:"content",Before:before,After:before},{Path:"new",Change:"added",After:before}]}})`);
 assert.equal(view.match(/archive-pick/g).length,2);
 assert.match(view,/选择旧版/);
 assert.match(view,/下一页/);
 assert.match(view,/&lt;old&gt;/);
 assert.doesNotMatch(view,/<new>|<tag>|<gone>|<target>/);
});
test("recovery preview distinguishes estimated space, free space and the comparison version",()=>{
 const {run}=consoleUI();
 const html=run(`archivePreviewHTML({Scope:{MissingFrom:"<later>",Paths:["x"],Files:1,Entries:1,Bytes:50},Budget:{Estimate:8242,Files:1,Inodes:2,Free:1000000,Warning:true}})`);
 assert.match(html,/&lt;later&gt;/);
 assert.match(html,/80%/);
 assert.match(html,/可用空间/);
 assert.match(html,/预计写入/);
 assert.match(html,/2 \/ 未报告/);
 const inodeWarning=run('archiveBudgetHTML({Estimate:8242,Files:1,Inodes:2,Free:1000000,FreeInodes:170,Warning:true})');
 assert.match(inodeWarning,/2 \/ 170/);
 assert.match(inodeWarning,/空间或 inode 使用率已达到 80%/);
 const unknown=run('archiveBudgetHTML({Estimate:8242,Files:1,Inodes:2,Free:1000000,FreeInodes:0,Warning:false})');
 assert.match(unknown,/2 \/ 未报告/);
 assert.doesNotMatch(unknown,/80%/);
});

test("archive path timeline distinguishes unreadable, deleted and verified points",()=>{
 const {run}=consoleUI();
 const view=run(`archiveTimelineHTML({Path:"<path>",Pool:"<vault>",Name:"job",Next:"1",Items:[
 {Change:"deleted",Origin:"<origin>"},{Change:"unavailable"},{Change:"unknown",Item:{Kind:"dir",Modified:0}},
 {Change:"content",Item:{Kind:"file",Bytes:10,Modified:0},Digest:"<digest>",Verified:true}
 ]},"")`);
 assert.match(view,/清单不可读/);assert.match(view,/已删除/);assert.match(view,/无法比较/);
 assert.match(view,/读回通过/);assert.match(view,/更早记录/);
 assert.equal(view.match(/archive-check-file/g).length,1);
 assert.equal(view.match(/archive-path-preview/g).length,2);
 assert.doesNotMatch(view,/<digest>|<vault>|<origin>|<path>/);
});

test("previous restore report names each change",()=>{
 const {run}=consoleUI();
 const view=run(`archiveScopeHTML({Paths:["<a>","b"],Changes:["content","deleted"],ComparedWith:"<v>",Bytes:10,Entries:2,Files:2})`);
 assert.match(view,/内容变化/);assert.match(view,/已删除/);
 assert.match(view,/&lt;v&gt;/);assert.match(view,/&lt;a&gt;/);
});

test("path labels distinguish hidden whitespace from literal escapes without changing selections",()=>{
 const {run}=consoleUI();
 const paths=["报告 甲","报告  甲","报告\t甲","报告\n甲","报告\r甲","报告\\n甲"," 报告 甲","报告 甲 ",'"报告\\n甲"', "报告\u200b甲","目录 /文件","目录/ 文件","甲\u202e乙","甲\u00a0乙","甲\u0001乙"];
 const labels=run("const paths="+JSON.stringify(paths)+";paths.map(pathLabel)");
 assert.equal(labels[0],paths[0]);
 assert.equal(new Set(labels.map(x=>x.trim().replace(/\s+/g," "))).size,paths.length);
 for(const [i,label] of labels.entries()){
  assert.doesNotMatch(label,/[\t\r\n\u200b\u202e\u00a0\u0001]|  /);
  if(i)assert.equal(JSON.parse(label),paths[i]);
 }
 assert.deepEqual(Array.from(run("restoreSelection(new Set(paths),false).Paths")),paths);
});
test("file tables, previews and review reports use the same escaped path labels",()=>{
 const {run}=consoleUI();
 run(`const Path="<x>\\\\n\\n a",item={Path,Kind:"file",Bytes:1,Index:0,Recoverable:true,Kinds:["content"]};
  const f={dir:"",query:"",page:{Items:[item]},chosen:new Set([Path])};
  const check={Run:{state:"failed"},Items:[{...item,State:"failed"}]};`);
 for(const view of ["fileRows([item],f.chosen,false)","selectionSummary([Path])","matchedPath({MatchedPath:Path})",
  "archiveFilesHTML(f)","archiveScopeHTML({Paths:[Path]})","archiveTimelineHTML({Path,Items:[]})",
  "checkPreviewHTML(check)","checkReportHTML(check)","reviewChoices(new Map([[0,Path]]))",
  "reviewHTML({Run:{},Result:{Differences:1,Counts:{},Issues:[item]}})","repairFileHTML({Path,Items:[]},[''])"]){
  const html=run(view);
  assert.ok(html.includes(run("esc(pathLabel(Path))")),view);
  assert.doesNotMatch(html,/<x>/);
 }
 assert.equal(run("check.Items[0].Path"),"<x>\\n\n a");
});

test("batch check progress counts completed files and offers cancellation while active",()=>{
 const {run}=consoleUI();
 const html=run(`checkHistoryHTML({Next:"4",Items:[{id:"a",state:"running",passed:"2",failed:"1",total:"6",phase:"<phase>"},{id:"b",state:"canceling",passed:"0",failed:"0",total:"2"}]},"")`);
 assert.match(html,/value="3" max="6"/);
 assert.match(html,/更早记录/);
 assert.match(html,/&lt;phase&gt;/);
 assert.equal(html.match(/archive-check-cancel/g).length,1);
});
test("batch report filters unresolved items and exports the complete report",async()=>{
 const {run}=consoleUI();
 const html=run(`const checked={Run:{id:"c",name:"<job>",state:"interrupted",passed:"1",failed:"1",total:"3"},Items:[
 {Path:"done",State:"passed"},{Path:"<file>",State:"failed",Detail:"<note>",Digest:"<hash>"},{Path:"waiting",State:"pending"}]};
 checkReportHTML(checked,"","unresolved")`);
 assert.match(html,/预览重试 2 项/);
 assert.match(html,/&lt;file&gt;/);
 assert.match(html,/未完成/);
 assert.doesNotMatch(html,/done|<file>|<job>|<note>|<hash>/);
 await run(`page="versions";dialog.open=true;archiveView={checked,seq:0};
 let file,download;globalThis.URL={createObjectURL(b){file=b;return "blob:check"}};
 document.createElement=()=>({click(){download=this.download}});globalThis.setTimeout=()=>{};
 archiveCommand("archive-check-export","")`);
 assert.equal(run("download"),"archive-check-c.json");
 assert.equal(JSON.parse(await run("file.text()")).Items.length,3);
});

test("readback retry must match every filtered file in the displayed report",async()=>{
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;
  const Run={id:"c",copy:"1",origin:"v",destination:"safe",state:"interrupted"};
  const failed=Array.from({length:101},(_,i)=>({Path:"file"+i,State:"failed",Digest:"h"+i,Bytes:i}));
  const pending={Path:"waiting",Digest:"other",Bytes:0,State:"pending"};
  const checked={Run,Items:[{Path:"done",State:"passed"},...failed,pending]};
  archiveView={checked,seq:0,checkFilter:"failed",checkPage:0};
  const plan={Copy:"1",Origin:"v",RetryOf:"c",Destination:"safe",Items:failed.map(x=>({...x,State:"pending"}))};
  let result;api=async()=>result`);
 for(const change of ['{Destination:"other"}','{Items:plan.Items.slice(0,100)}',
  '{Items:[...plan.Items.slice(0,100),pending]}','{Items:[{...plan.Items[0],Bytes:9},...plan.Items.slice(1)]}',
  '{Items:[{...plan.Items[0],Digest:"other"},...plan.Items.slice(1)]}']){
  await assert.rejects(run(`result={...plan,...${change}};archiveCommand("archive-check-retry")`),/重试范围/);
  assert.equal(run("archiveView.check"),undefined);
 }
 await run('result=plan;archiveCommand("archive-check-retry")');
 assert.equal(run("archiveView.check.Items.length"),101);
 await run('archiveView.checkFilter="all";result={...plan,Items:[...plan.Items,pending]};archiveCommand("archive-check-retry")');
 assert.equal(run("archiveView.check.Items.length"),102);
});

function archivePollUI(){
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;archiveView={seq:0};
 let poll=null,requests=[],failure=null,state="running";
 globalThis.setTimeout=(fn,ms)=>{if(ms===3000)return poll=fn};
 globalThis.clearTimeout=id=>{if(id===poll)poll=null};
 const tick=()=>{const fn=poll;poll=null;return fn()};
 api=async(path,method="GET")=>{
  requests.push(method+" "+path);
  if(failure)throw failure;
  const row={id:"r",phase:"phase-"+state,state,total:"1",passed:"0",failed:"0"};
  if(path.startsWith("archive-restores?"))return {Items:[{...row,state:"succeeded",reviewState:state}]};
  if(path.startsWith("archive-checks?"))return {Items:[row]};
  if(path.includes("/directories?"))return {Review:"r",Filter:"active",Counts:{active:state==="running"?1:0},Items:[]};
  return {Run:row,Items:[]};
 };`);
 return run;
}

test("archive polling recovers from transient reads and stops on completion",async()=>{
 for(const [op,id] of [["archive-report","r"],["archive-check-report","r"],["archive-check-history","50"],["archive-review-show","r"],["archive-dir-filter","active"]]){
  const run=archivePollUI();
  await run(`archiveView.directories={data:{Review:"r"},pages:[""]};archiveCommand("${op}","${id}")`);
  const first=run('$("#detail").innerHTML');
  assert.equal(run("typeof poll"),"function",op);
  for(const error of ['new TypeError("offline")','Object.assign(Error("unavailable"),{status:503})']){
   await run(`failure=${error};tick()`);
   assert.equal(run('$("#detail").innerHTML'),first);
   assert.match(run('$("#dialogError").textContent'),/正在重连/,op);
   assert.equal(run("typeof poll"),"function",op);
  }
  await run('failure=null;state="interrupted";tick()');
  assert.equal(run("poll"),null);
  assert.equal(run('$("#dialogError").textContent'),"");
  assert.notEqual(run('$("#detail").innerHTML'),first);
  assert.equal(run('requests.length===4&&requests.every(r=>r===requests[0]&&r.startsWith("GET "))'),true);
 }
});

test("archive retries only the status read after a review submission",async()=>{
 const run=archivePollUI();
 run('globalThis.confirm=()=>true;archiveView.report={Run:{id:"a"},CanReview:true};failure=new TypeError("connection lost")');
 await run('archiveCommand("archive-review-start","a")');
 assert.equal(run("poll"),null);
 assert.equal(run('requests.join()'),"POST archive-restores/a/reviews");
 assert.match(run('$("#detail").innerHTML'),/未能确认.*archive-report.*data-id="a"/);
 assert.doesNotMatch(run('$("#detail").innerHTML'),/archive-review-start/);
 await run(`requests=[];archiveView.report={Run:{id:"a"},CanReview:true,Reviews:[{id:"latest"},{id:"older"}]};
  let sent;
  const read=api;
  api=async(path,method="GET",body)=>{
   if(method==="GET")return read(path,method);
   sent=body;
   requests.push(method+" "+path);return {id:"r"};
  };
  archiveCommand("archive-review-start","a")`);
 assert.equal(run("sent.PreviousReview"),"latest");
 assert.match(run('$("#detail").innerHTML'),/复查已入队/);
 await run('failure=null;state="succeeded";tick()');
 assert.equal(run("poll"),null);
 assert.equal(run('requests.join("|")'),"POST archive-restores/a/reviews|GET restore-reviews/r|GET restore-reviews/r");
});

test("archive review submissions require the displayed restore and preserve explicit rejections",async()=>{
 const run=archivePollUI();
 run('globalThis.confirm=()=>true;archiveView.report={Run:{id:"a"},CanReview:true}');
 await assert.rejects(run('archiveCommand("archive-review-start","b")'),/刷新/);
 assert.equal(run("requests.length"),0);
 run('let submitted;api=async(path,method,body)=>{submitted=body;throw Object.assign(Error("记录已变化"),{status:403})}');
 await assert.rejects(run('archiveCommand("archive-review-start","a")'),/记录已变化/);
 assert.equal(run("submitted.PreviousReview"),"");
 assert.equal(run("poll"),null);
});

test("lost replica acknowledgements retire the preview and link only its reserved task",async()=>{
 for(const [op,plan,detail] of [["archive-apply","plan","archive-report"],["archive-check-apply","check","archive-check-report"]]){
  for(const reply of ['throw new TypeError("connection reset")','throw Object.assign(Error("unavailable"),{status:503})','return {id:"different"}']){
   const run=archivePollUI();
   await run(`globalThis.confirm=()=>true;archiveView.${plan}={ID:"expected",Copy:"1",Pool:"store",Items:[{}],Token:"hidden"};
    api=async(path,method)=>{requests.push(method+" "+path);${reply}};
    archiveCommand("${op}")`);
   const html=run('$("#detail").innerHTML');
   assert.match(html,/未能确认/);
   assert.ok(html.includes('data-do="'+detail+'" data-id="expected"'));
   assert.doesNotMatch(html,/different|hidden|data-do="archive-(check-)?apply"|已入队/);
   await run(`archiveCommand("${op}")`);
   assert.equal(run("requests.length"),1);
   assert.equal(run("poll"),null);
  }
 }
});

test("an uncertain directory batch links each selected restore without resubmitting",async()=>{
 const run=archivePollUI();
 await run(`archiveView.directories={plan:{Review:"r",Token:"hidden",Items:[{id:"a"},{id:"b"}]}};
  failure=new TypeError("connection reset");archiveCommand("archive-dir-apply")`);
 const html=run('$("#detail").innerHTML');
 assert.match(html,/未能确认/);
 for(const id of ["a","b"])assert.ok(html.includes('data-do="archive-report" data-id="'+id+'"'));
 assert.doesNotMatch(html,/hidden|archive-dir-apply/);
 assert.equal(run("archiveView.directories.plan"),undefined);
 assert.equal(run("requests.length"),1);
});

test("uncertain cancellations and whole-copy checks keep the original record reachable",async()=>{
 for(const [op,detail] of [["archive-cancel","archive-report"],["archive-check-cancel","archive-check-report"],["archive-review-cancel","archive-review-show"],["archive-check-review","archive-check-report"]]){
  const run=archivePollUI();
  await run(`globalThis.confirm=()=>true;
   archiveView.checked={Run:{id:"r",copy:"1",warningSince:"10",enabled:"1",state:"failed",copyState:"succeeded"}};
   failure=Object.assign(Error("timeout"),{status:408});
   archiveCommand("${op}","r")`);
  const html=run('$("#detail").innerHTML');
  assert.match(html,/未能确认/);
  assert.ok(html.includes('data-do="'+detail+'" data-id="r"'));
  assert.equal(run("requests.length"),1);
  assert.equal(run("poll"),null);
 }
});

test("archive history follows an active review on a completed restore without losing its filter",async()=>{
 const run=archivePollUI();
 await run('archiveView.historyFilter="retry";archiveCommand("archive-history","100")');
 assert.equal(run("typeof poll"),"function");
 await run('state="interrupted";tick()');
 assert.equal(run("poll"),null);
 assert.match(run('$("#detail").innerHTML'),/中断/);
 assert.equal(run('requests.join("|")'),"GET archive-restores?before=100&filter=retry|GET archive-restores?before=100&filter=retry");
});

test("archive polling clears revoked reports and ignores expired callbacks",async()=>{
 for(const status of [403,404]){
  const run=archivePollUI();
  await run('archiveCommand("archive-report","r")');
  await run(`failure=Object.assign(Error("denied"),{status:${status}});tick()`);
  assert.equal(run("poll"),null);
  assert.equal(run('$("#detail").innerHTML'),"");
  assert.equal(run("archiveView"),null);
  assert.match(run('$("#dialogError").textContent'),/权限/);
 }
 for(const change of ['dialog.open=false','data.me.CSRF="new"','stopArchiveView()','page="jobs"','archiveView.seq++']){
  const run=archivePollUI();
  await run('archiveCommand("archive-report","r")');
  const pending=run('let reject;api=()=>new Promise((_,fail)=>reject=fail);tick()');
  run(change+';$("#dialogError").textContent="new";reject(new TypeError("offline"))');
  await pending;
  assert.equal(run("poll"),null);
  assert.equal(run('$("#dialogError").textContent'),"new");
 }
});

test("archive exports preserve scheduled and in-flight report refreshes",async()=>{
 for(const batch of [true,false]){
  const {run}=consoleUI();
  const op=batch?"archive-check-export":"archive-export";
  await run(`page="versions";dialog.open=true;archiveView={seq:0};
   let poll,finish,downloads=0;
   globalThis.setTimeout=(fn,ms)=>{if(ms===3000)return poll=fn};
   globalThis.clearTimeout=id=>{if(id===poll)poll=null};
   globalThis.URL={createObjectURL:()=>"blob:report"};
   document.createElement=()=>({click(){downloads++}});
   const report=${batch}
    ? {Run:{id:"c",state:"failed",copyState:"running",warningSince:"12345",passed:"0",failed:"1",total:"1"},Items:[{Path:"a",State:"failed"}]}
    : {Run:{id:"c",state:"running"}};
   api=async()=>report;
   archiveCommand("${batch?"archive-check-report":"archive-report"}","c")`);
  if(batch)await run('archiveCommand("archive-check-filter","failed")');
  assert.match(run('$("#detail").innerHTML'),/每 3 秒刷新/);
  await run(`archiveCommand("${op}")`);
  assert.equal(run("typeof poll"),"function");
  const refresh=run("api=()=>new Promise(resolve=>finish=resolve);poll()");
  await run(`archiveCommand("${op}")`);
  assert.equal(run("downloads"),2);
  run(`finish({...report,Run:{...report.Run,${batch?'copyState:"succeeded",warningSince:""':'state:"succeeded"'}}})`);
  await refresh;
  assert.doesNotMatch(run('$("#detail").innerHTML'),/每 3 秒刷新|待整版复核/);
 }
});

test("directory preview shows skipped links, logical size and distinct part bytes",()=>{
 const {run}=consoleUI();
 const html=run(`checkPreviewHTML({Name:"<name>",Directories:2,SkippedLinks:1,Bytes:2,ReadBytes:16777216,Parts:1,Items:[{Path:"<a>",Bytes:2}]})`);
 assert.match(html,/选中 2 个目录/);
 assert.match(html,/跳过 1 个符号链接/);
 assert.match(html,/逻辑大小 2 B/);
 assert.match(html,/预计读取 1 个分卷 · 16.0 MiB/);
 assert.doesNotMatch(html,/<name>|<a>/);
});
test("verified parts advance before a file completes and legacy records retain file progress",()=>{
 const {run}=consoleUI();
 const html=run(`const task={passed:"0",failed:"0",total:"1",readParts:"1",parts:"2",readBytes:"16777216",plannedBytes:"33554432"};
 checkProgress(task)`);
 assert.match(html,/value="16777216" max="33554432"/);
 assert.match(html,/文件 0\/1/);
 assert.match(html,/分卷通过 1\/2/);
 assert.match(run('checkProgress({...task,plannedBytes:"0"})'),/仅空文件/);
 const legacy=run('checkProgress({...task,plannedBytes:""})');
 assert.doesNotMatch(legacy,/分卷通过|仅空文件|NaN/);
 assert.match(legacy,/文件 0\/1/);
});

test("large check preview shows the last page but confirms all batches",()=>{
 const {run}=consoleUI();
 const html=run(`checkPreviewHTML({Items:Array.from({length:205},(_,i)=>({Path:"file-"+i+"!",Bytes:1})),Batches:3,BatchSize:100},null,2)`);
 assert.match(html,/第 3 \/ 3 页/);
 assert.match(html,/分 3 批执行/);
 assert.match(html,/file-204!/);
 assert.doesNotMatch(html,/file-199!|下一页/);
 assert.match(html,/确认批量读回/);
});
test("large report filters across pages and links the parent check",()=>{
 const {run}=consoleUI();
 const html=run(`const batch={Run:{id:"child",retryOf:"parent",state:"failed",total:"205",passed:"1",failed:"103"},
 Items:Array.from({length:205},(_,i)=>({Path:"item-"+i+"!",State:i===0?"passed":i<104?"failed":"pending"}))};
 checkReportHTML(batch,"","failed",1)`);
 assert.match(html,/预览重试 103 项/);
 assert.match(html,/查看原报告/);
 assert.match(html,/第 2 \/ 2 页/);
 assert.match(html,/item-103!/);
 assert.doesNotMatch(html,/item-0!|item-104!/);
 const pending=run('checkReportHTML(batch,"","pending",0)');
 assert.match(pending,/预览重试 101 项/);
 assert.match(pending,/item-104!/);
 assert.doesNotMatch(pending,/item-103!/);
});

test("readback warnings remain visible on a successful retry and in the restore preview",()=>{
 const {run}=consoleUI();
 const view=run(`const warning={state:"succeeded",copy:"22",enabled:"1",copyState:"succeeded",warningSince:"12345"};
 checkReviewHTML(warning)`);
 assert.match(view,/安排整版复核/);
 assert.match(run('archivePreviewHTML({WarningSince:"12345"})'),/优先选择其他已复核版本/);
 assert.match(run('checkReviewHTML({...warning,copyState:"failed"})'),/重试整版复核/);
 assert.match(run('checkReviewHTML({...warning,copyState:"running"})'),/运行中/);
 assert.doesNotMatch(run('data.me.Role="restorer";checkReviewHTML(warning)'),/archive-check-review/);
 assert.equal(run('checkReviewHTML({})'),"");
});
test("replica summary and incident label identify a readback warning",()=>{
 const {run}=consoleUI();
 assert.equal(run('replicaNotice("readback-22")'),"副本文件读回失败 · #22");
 const html=run('replicaHealth({sourceOrigin:"v",sourceState:"unverified",readback:"<alert>"})');
 assert.match(html,/待整版复核/);
 assert.match(html,/&lt;alert&gt;/);
 assert.doesNotMatch(html,/已读回通过/);
});

test("readback incident shows only actionable rechecks and escapes copy details",()=>{
 const {run}=consoleUI();
 const html=run(`const incident={id:"8",status:"claimed"},copy={copy:"22",state:"failed",target:"<vault>",origin:"<version>",phase:"<error>",token:"ticket"};
 incidentReadbackHTML(incident,copy,false)`);
 assert.match(html,/重试整版复核/);
 assert.match(html,/&lt;vault&gt;/);
 assert.doesNotMatch(html,/<vault>|<version>|<error>/);
 assert.doesNotMatch(run('incidentReadbackHTML({...incident,status:"resolved"},copy,false)'),/incident-recheck/);
 assert.doesNotMatch(run('incidentReadbackHTML(incident,copy,true)'),/incident-recheck/);
 assert.match(run('incidentReadbackHTML(incident,{busy:"1"},false)'),/稍后刷新/);
});
test("path history preserves the full-copy warning after a successful file read",()=>{
 const {run}=consoleUI();
 const html=run(`archiveTimelineHTML({Items:[{Copy:"22",Origin:"v",WarningSince:"12345",Change:"first",Verified:true,Item:{Kind:"file",Bytes:3,Modified:0}}]},"")`);
 assert.match(html,/待整版复核/);
 assert.match(html,/读回通过/);
});

test("same version choices restrict busy and warned pools and preserve paths",()=>{
 const {run}=consoleUI();
 const html=run(`alternativeHTML({list:{Copy:"1",Pool:"<pool>",Origin:"<id>",Destinations:["a","b"],Items:[
 {id:"2",pool:"mirror",busy:"0"},{id:"3",pool:"busy",busy:"1"},{id:"4",pool:"bad",warningSince:"12345"}
 ]},paths:["<dir>/file"],dest:"b"})`);
 assert.match(html,/预览所选路径/);
 assert.equal(html.match(/archive-alt-preview/g).length,1);
 assert.equal(html.match(/archive-alt-check/g).length,1);
 assert.match(html,/已有恢复任务/);
 assert.match(html,/待整版复核/);
 assert.match(html,/value="b" selected/);
 assert.match(html,/&lt;dir&gt;/);
 assert.doesNotMatch(html,/<pool>|<id>|<dir>|整版预览/);
});
test("alternative checks escape failures and retries require known scope",()=>{
 const {run}=consoleUI();
 const html=run(`alternativeHTML({list:{Items:[{id:"2"}],Destinations:["x"]},checks:{2:{error:"<offline>"}},paths:[],run:"3"})`);
 assert.match(html,/&lt;offline&gt;/);
 assert.match(html,/返回恢复详情/);
 assert.match(html,/原目标不可用，请重新选择/);
 assert.doesNotMatch(run(`archiveReportHTML({Run:{state:"failed"}})`),/换池重试/);
 assert.match(run(`archiveReportHTML({Run:{state:"interrupted"},Scope:null,RetryAvailable:true})`),/换池重试整版/);
});
test("alternative recovery receipts identify requested and used copies",()=>{
 const {run}=consoleUI();
 const html=run(`archiveReportHTML({Run:{state:"succeeded",reference:"1",copy:"2",pool:"<other>"}},"")`);
 assert.match(html,/原副本 #1 · 实际恢复副本 #2/);
 assert.doesNotMatch(html,/<other>/);
 const empty=run(`alternativeHTML({list:{Items:[],Destinations:["x"]},paths:[]})`);
 assert.match(empty,/未找到符合条件的同版本副本/);
});

test("retry details require a fresh destination and preserve previous reports",()=>{
 const {run}=consoleUI();
 const html=run(`archiveReportHTML({Run:{id:"f",copy:"1",state:"failed",destination:"old"},RetryAvailable:true,Scope:null,Destinations:["new","<dir>"],NextRetry:{id:"c",pool:"<vault>",state:"canceled"}})`);
 assert.match(html,/原目标不可用，请重新选择/);
 assert.match(html,/原池重试整版/);
 assert.match(html,/查看重试任务/);
 assert.doesNotMatch(html,/<vault>|<dir>/);
 const queued=run(`archiveReportHTML({Run:{id:"q",state:"queued",retryOf:"f"}})`);
 assert.match(queued,/查看原任务/);
 assert.match(queued,/取消排队/);
 assert.match(queued,/每 3 秒刷新/);
 assert.doesNotMatch(queued,/换池重试/);
});
test("archive reports expose final publication failures after an automatic refresh",async()=>{
 const {run}=consoleUI();
 await run(`page="versions";dialog.open=true;archiveView={seq:0};let refreshReport;
 globalThis.setTimeout=fn=>{refreshReport=fn};
 const phase="隔离目录已生成，但同步失败，请核对目标目录和存储状态";
 const record={id:"r",copy:"1",destination:"alpha",state:"running",phase:"正在发布隔离目录"};
 api=async()=>({Run:{...record},RetryAvailable:record.state==="failed",Scope:null,Destinations:["alpha","beta"]});
 archiveCommand("archive-report","r")`);
 await run(`dialog.scrollTop=360;record.phase=phase;record.state="failed";refreshReport()`);
 const detail=run('$("#detail").innerHTML');
 assert.equal(run("dialog.scrollTop"),0);
 assert.ok(detail.includes(run("phase")));
 assert.ok(run('archiveHistoryHTML({Items:[record]})').includes(run("phase")));
 assert.doesNotMatch(detail,/未发布隔离目录|停止恢复|已恢复 0 项/);
 assert.match(detail,/重试会创建新目录/);
 await run(`record.state="interrupted";record.phase="服务中断，请核对隔离目录 <test>";dialog.scrollTop=360;archiveCommand("archive-report","r")`);
 assert.equal(run("dialog.scrollTop"),0);
 assert.match(run('$("#detail").innerHTML'),/服务中断，请核对隔离目录 &lt;test&gt;/);
});
test("refreshing a failed restore keeps the retry destination only for that run",async()=>{
 const {run}=consoleUI();
 const detail=()=>run('$("#detail").innerHTML');
 await run(`page="versions";dialog.open=true;archiveView={seq:0};let destinations=["alpha","beta"];
 api=async path=>({Run:{id:path.split("/").pop(),state:"failed",copy:"1",destination:"alpha"},RetryAvailable:true,Scope:null,Destinations:destinations});
 archiveCommand("archive-report","r")`);
 await run('dialog.scrollTop=200;$("#archiveRetryDest").value="beta";archiveCommand("archive-report","r")');
 assert.match(detail(),/value="beta" selected/);
 assert.equal(run("dialog.scrollTop"),200);
 await run(`const loadReport=api;
 api=async(path,method,body)=>({RetryOf:"r",Copy:"1",Destination:body.Target,Scope:null});
 archiveCommand("archive-retry","r")`);
 assert.match(detail(),/隔离目标 · beta/);
 await run('api=loadReport;$("#archiveRetryDest").value=undefined;archiveCommand("archive-report","r")');
 assert.match(detail(),/value="beta" selected/);
 await run('destinations=["alpha"];archiveCommand("archive-report","r")');
 assert.match(detail(),/原目标不可用，请重新选择/);
 assert.doesNotMatch(detail(),/value="alpha" selected/);
 await run('destinations=["alpha","beta"];archiveCommand("archive-report","other")');
 assert.match(detail(),/value="alpha" selected/);
 assert.doesNotMatch(detail(),/value="beta" selected/);
});
test("history displays retry links and filtered pagination",()=>{
 const {run}=consoleUI();
 const html=run(`archiveHistoryHTML({Items:[{state:"failed",retryOf:"<abc>"}],Next:"12"},"18","retry")`);
 assert.match(html,/查看原任务/);
 assert.doesNotMatch(html,/<abc>/);
 assert.match(html,/更早记录/);
 assert.match(html,/失败或中断/);
});

test("only running restores before publication offer stop",()=>{
 const {run}=consoleUI();
 for(const state of ["queued","stopped","interrupted","failed","succeeded","partial"]){
  assert.doesNotMatch(run(`archiveStopButton({state:"${state}",canStop:"1"})`),/停止恢复/);
 }
 assert.match(run(`archiveHistoryHTML({Items:[{id:"a",state:"running",canStop:"1"}]})`),/停止恢复/);
 assert.doesNotMatch(run(`archiveReportHTML({Run:{state:"running",phase:"正在发布隔离目录"}})`),/停止恢复/);
 const html=run(`archiveReportHTML({Run:{state:"stopped"},Progress:{Known:true,ReadBytes:50,TotalBytes:100,VerifiedBytes:10,VerifiedFiles:1,TotalFiles:10}})`);
 assert.match(html,/从头恢复/);
 assert.match(html,/已读 \/ 所选数据/);
 assert.match(html,/1 \/ 10/);
 assert.doesNotMatch(html,/此记录没有读回统计/);
});

test("review report filters issues, escapes file names and restricts selection",()=>{
 const {run}=consoleUI();
 const html=run(`reviewHTML({Run:{state:"partial"},Result:{Counts:{content:1,extra:1},Differences:2,Issues:[
 {Path:"<extra>",Kinds:["extra"]},{Path:"<file>",Kinds:["content","mtime"],Recoverable:true}]}})`);
 assert.match(html,/&lt;extra&gt;/);
 assert.match(html,/&lt;file&gt;/);
 assert.equal(html.match(/checkbox/g).length,1);
 assert.match(html,/内容变化、修改时间变化/);
 assert.match(html,/导出复查 JSON/);
 const running=run(`reviewHTML({Run:{state:"running"}})`);
 assert.match(running,/取消复查/);
 assert.doesNotMatch(running,/导出复查/);
});
test("directory review entry requires a published restore and current authorization",()=>{
 const {run}=consoleUI();
 assert.doesNotMatch(run(`reviewHistoryHTML({state:"failed"},[],true)`),/复查恢复目录/);
 assert.match(run(`reviewHistoryHTML({state:"succeeded"},[],true)`),/复查恢复目录/);
 assert.doesNotMatch(run(`reviewHistoryHTML({state:"succeeded"},[],false)`),/复查恢复目录/);
});

test("review paging keeps global indices and flags truncated legacy reports",()=>{
 const {run}=consoleUI();
 const html=run(`reviewHTML({Run:{state:"partial"},Stored:100,Truncated:true,Next:"152",Result:{Differences:205,Counts:{missing:200},Issues:[
 {Index:151,Path:"<file>",Kinds:["missing"],Recoverable:true}]}},{pages:["","101"],query:'"<tag>',chosen:new Map([[151,"<file>"],[4,"<other>"]])})`);
 assert.match(html,/旧报告仅保存 100 条差异/);
 assert.match(html,/value="151" checked/);
 assert.match(html,/已选 2 \/ 1000/);
 assert.match(html,/上一页/);
 assert.match(html,/下一页/);
 assert.doesNotMatch(html,/<file>|<other>|<tag>/);
});
test("review pagination and manual selection preserve the batch size for this report only",async()=>{
 const {run}=consoleUI();
 await run(`page="versions";dialog.open=true;archiveView={seq:0};
  const report={Run:{id:"r",state:"partial"},Coverage:{Pending:1200,Total:1200},Next:"100",
   Result:{Differences:1200,Counts:{content:1200},Issues:[{Index:5,Path:"a",Kinds:["content","mode"],Recoverable:true}]}};
  api=async()=>report;
  archiveCommand("archive-review-show","r")`);
 const detail=()=>run('$("#detail").innerHTML');
 assert.match(detail(),/内容变化、权限变化/);
 await run('$("#reviewQuery").value="";$("#reviewLimit").value="7";archiveCommand("archive-review-page-add")');
 assert.match(detail(),/id="reviewLimit" value="7"/);
 await run('archiveCommand("archive-review-next","100")');
 assert.match(detail(),/第 2 页/);
 assert.match(detail(),/id="reviewLimit" value="7"/);
 assert.equal(run('archiveView.reviewPage.chosen.get(5)'),"a");
 await run('api=async()=>({...report,Run:{id:"other",state:"partial"}});archiveCommand("archive-review-show","other")');
 assert.match(detail(),/id="reviewLimit" value="1000"/);
 assert.equal(run('archiveView.reviewPage.chosen.size'),0);
});

test("pending batch preview checks the latest size and filter without replacing manual picks",async()=>{
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;
  $("#reviewQuery").value="";$("#reviewLimit").value="7";
  const chosen=new Map([[5,"a"]]);
  archiveView={seq:0,review:{Run:{id:"r",copy:"c",origin:"v",destination:"safe"}},reviewPage:{chosen,query:"",filter:"all"}};
  confirm=()=>true;
  api=async(path,method,body)=>({Review:"r",Copy:"c",Origin:"v",Destination:"safe",Batch:{Limit:body.Limit,Pending:1},Scope:{Paths:["b"],Files:1}});
  const batch=()=>archiveCommand("archive-review-batch","r");`);
 await assert.rejects(run('const first=batch();$("#reviewLimit").value="1";first'),/每批文件数发生变化/);
 await assert.rejects(run('const second=batch();$("#reviewQuery").value="new";second'),/请先搜索路径/);
 assert.equal(run("archiveView.plan"),undefined);
 await run('$("#reviewQuery").value="";batch()');
 assert.equal(run("archiveView.plan.Batch.Limit"),1);
 assert.equal(run("archiveView.plan.Scope.Paths[0]"),"b");
 assert.equal(run("chosen.get(5)"),"a");
});

test("manual repair preview refuses a response for files unchecked while waiting",async()=>{
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;
  const chosen=new Map([[5,"a"]]);
  archiveView={seq:0,review:{Run:{id:"r",copy:"c",origin:"v",destination:"safe"}},reviewPage:{chosen}};
  const plan={Review:"r",Copy:"c",Origin:"v",Destination:"safe",Scope:{Paths:["a"],Files:1,Entries:1,Bytes:1}};
  let release;
  api=()=>new Promise(resolve=>release=resolve);
  const pending=archiveCommand("archive-review-repair","r");
  toggleReviewFile(chosen,{Index:5,Path:"a",Recoverable:true},false)`);
 await assert.rejects(run("release(plan);pending"),/已选文件发生变化/);
 assert.equal(run("archiveView.plan"),undefined);
 await run('chosen.set(5,"a");api=async()=>plan;archiveCommand("archive-review-repair","r")');
 assert.match(run('$("#detail").innerHTML'),/确认按路径恢复/);
});

test("review selection enforces the 1000-file limit across pages",()=>{
 const {run}=consoleUI();
 run(`globalThis.picks=new Map();for(let i=0;i<1000;i++) toggleReviewFile(picks,{Index:i,Path:String(i),Recoverable:true},true)`);
 assert.equal(run(`toggleReviewFile(picks,{Index:1220,Recoverable:true},true)`),false);
 assert.equal(run(`toggleReviewFile(picks,{Index:1,Recoverable:true},false)`),true);
 assert.equal(run(`toggleReviewFile(picks,{Index:1230,Recoverable:false},true)`),false);
 assert.equal(run(`toggleReviewFile(picks,{Index:1220,Recoverable:true},true)`),true);
 assert.equal(run("picks.size"),1000);
});

test("review bulk operations merge without partial selection on overflow",()=>{
 const {run}=consoleUI();
 run(`globalThis.keep=new Map([[7,"a"]]);globalThis.more=addReviewFiles(keep,[{Index:7,Path:"a"},{Index:9,Path:"b"}])`);
 assert.equal(run("more.size"),2);
 assert.throws(()=>run(`addReviewFiles(keep,Array.from({length:1000},(_,i)=>({Index:i+10,Path:"b"})))`),/超过 1000/);
 assert.equal(run("keep.size"),1);
});
test("review repair history escapes labels and incomplete reports disable select-all",()=>{
 const {run}=consoleUI();
 const html=run(`reviewHTML({Run:{state:"partial"},Truncated:true,Stored:1,Result:{Differences:150,Issues:[{Path:"合同",Kinds:["size"],Recoverable:true}],Counts:{}},Repairs:[{id:"<x>",pool:"<bad>",destination:"safe",state:"queued"}]})`);
 assert.match(html,/查看恢复结果/);
 assert.match(html,/选中本页文件/);
 assert.doesNotMatch(html,/选中全部匹配文件|<bad>|<x>/);
});

test("pending files and repair history distinguish partial publication from unfinished paths",()=>{
 const {run}=consoleUI();
 const html=run(`reviewHTML({Run:{state:"partial"},Coverage:{Total:20,Completed:5,Partial:3,Active:2,Pending:10},Result:{Differences:20,Issues:[],Counts:{missing:20}}},{pending:true,limit:7})`);
 assert.match(html,/已发布有提示/);
 assert.match(html,/预览下一批/);
 assert.match(html,/value="7"/);
 assert.match(html,/显示全部差异/);
 assert.doesNotMatch(html,/选中全部匹配文件/);
 const done=run(`reviewCoverageHTML({Total:20,Completed:20,Partial:0,Active:0,Pending:0},false,"id",1000)`);
 assert.doesNotMatch(done,/预览下一批/);
 assert.equal(run("reviewCoverageHTML(null,false,'',1)"),"");
});
test("directory acceptance shows coverage, pending and blocked locations",()=>{
 const {run}=consoleUI();
 const html=run(`directoryHTML({Review:"k",Filter:"all",Counts:{all:23,passed:19,pending:3,active:1},Next:"9",Items:[
  {id:"<x>",pool:"<vault>",destination:"safe",files:"1",bytes:"42",published:"partial"},
  {id:"busy",review:"v",state:"running",phase:"复查条目 12% · 12/100"},
  {id:"off",blocked:"<revoked>"}
 ]},["","32"])`);
 assert.equal(html.match(/class="review-dir"/g).length,1);
 for(const label of ["待复查 · 3","已通过 19 / 23 个目录","上一页","下一页","&lt;vault&gt;","&lt;revoked&gt;","复查条目 12%","导出本页 JSON"])assert.ok(html.includes(label),label);
 assert.doesNotMatch(html,/<vault>|<x>|<revoked>/);
 const empty=run(`directoryHTML({Review:"k",Filter:"pending",Counts:{},Items:[]},[""])`);
 assert.doesNotMatch(empty,/预览批量复查|导出本页|<progress/);
});
test("directory preview checks the current selection after a delayed response",async()=>{
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;
  const items=[{id:"a"},{id:"b"}];
  archiveView={seq:0,directories:{data:{Review:"k",Items:items}}};
  let checked=["a"],release;
  document.querySelectorAll=()=>checked.map(value=>({value}));
  api=(_,method,{Origins})=>new Promise(resolve=>release=()=>resolve({
   Review:"k",Token:"test",Items:items.filter(x=>Origins.includes(x.id))
  }));`);
 for(const updated of [[],["b"],["a","b"]]){
  const pending=run('checked=["a"];archiveCommand("archive-dir-preview")');
  run(`checked=${JSON.stringify(updated)};release()`);
  await assert.rejects(pending,/已选目录发生变化/);
  assert.equal(run("archiveView.directories.plan"),undefined);
 }
 await run('checked=["b"];const final=archiveCommand("archive-dir-preview");release();final');
 assert.equal(run("archiveView.directories.plan.Items[0].id"),"b");
 assert.match(run('$("#detail").innerHTML'),/确认提交复查/);
});

test("directory preview rejects stale rows even when a newer review has the same state",async()=>{
 const {run}=consoleUI();
 run(`page="versions";dialog.open=true;
  const current={id:"a",review:"old",state:"succeeded",destination:"safe",files:"1",bytes:"9"};
  const other={id:"b"};
  archiveView={seq:0,directories:{data:{Review:"k",Items:[current,other]}}};
  document.querySelectorAll=()=>[{value:"a"},{value:"b"}];
  let update;
  api=async()=>({Review:"k",Token:"test",Items:[{...current,...update},other]});`);
 for(const update of [{review:"new"},{state:"failed"},{destination:"other"},{bytes:"10"}]){
  await assert.rejects(run(`update=${JSON.stringify(update)};archiveCommand("archive-dir-preview")`),/刷新/);
  assert.equal(run("archiveView.directories.plan"),undefined);
 }
 await run('Object.assign(current,update);archiveCommand("archive-dir-preview")');
 assert.equal(run("archiveView.directories.plan.Items.length"),2);
});

test("directory preview displays read estimates and excludes the submission token",()=>{
 const {run}=consoleUI();
 const html=run(`directoryPreviewHTML({Token:"private-token",Bytes:300,Files:5,Items:[{id:"a",pool:"<pool>",destination:"<d>"},{id:"b"}]})`);
 assert.match(html,/2 个目录 · 5 个文件/);
 assert.match(html,/确认提交复查/);
 assert.doesNotMatch(html,/private-token|<pool>|<d>/);
});
test("file locations separate publication, review status and retry history",()=>{
 const {run}=consoleUI();
 const html=run(`repairFileHTML({Path:"<dir>/a",Review:"r",Next:"77",Items:[
 {id:"run",state:"partial",retryOf:"<x>",relative:"archive-run/<dir>/a",pool:"<pool>",review:"v",reviewState:"partial",check:"matched"},
 {id:"run2",review:"v2",reviewState:"partial",check:"different",kinds:"content,mtime"},
 {id:"run3",review:"v3",reviewState:"canceled",check:"unknown"},
 {id:"run4",state:"stopped",check:"unchecked"}
 ]},["","91"])`);
 for(const s of ["该文件一致","该文件有差异","内容变化、修改时间变化","未发布","结果未确认","重试自 &lt;x&gt;","archive-run/&lt;dir&gt;/a","上一页","下一页","导出本页 JSON"])assert.ok(html.includes(s),s);
 assert.doesNotMatch(html,/<dir>|<x>|<pool>/);
 const empty=run(`repairFileHTML({Published:true,Items:[]},[""])`);
 assert.match(empty,/尚无已发布位置/);
 assert.doesNotMatch(empty,/导出本页 JSON/);
});
test("file locations leave publication unconfirmed after sync failure or interruption",()=>{
 const {run}=consoleUI();
 for(const state of ["failed","interrupted","running"]){
  const phase=state==="failed"?"隔离目录已生成，但同步失败，请核对目标目录和存储状态":"等待核对隔离目录";
  const html=run(`repairFileHTML({Review:"r",Path:"a",Items:[{id:"run",state:"${state}",phase:"${phase}"}]},[""])`);
  assert.ok(html.includes(phase));
  assert.match(html,state==="running"?/等待发布结果/:/发布结果待核对/);
  assert.doesNotMatch(html,/未发布|archive-run\/a/);
 }
});
test("review status uses original issue numbers across filters",()=>{
 const {run}=consoleUI();
 const html=run(`reviewHTML({Run:{state:"partial"},Coverage:{},FileStates:{143:"active",200:"partial",300:"succeeded"},Result:{Differences:4,Counts:{missing:4},Issues:[143,200,300,401].map(Index=>({Index,Path:"x",Kinds:["missing"],Recoverable:true}))}})`);
 for(const [i,label] of [[143,"排队或执行中"],[200,"已发布有提示"],[300,"恢复成功"],[401,"待恢复"]]){
  assert.ok(html.includes(label+' <button class="" data-do="archive-file-history" data-id="'+i+'"'));
 }
});
test("next preview reports the remaining number of files",()=>{
 const {run}=consoleUI();
 const html=run(`archivePreviewHTML({Review:"id",Batch:{Pending:1005,Limit:1000},Scope:{Paths:["file"],Files:1000,Entries:1000,Bytes:5000}})`);
 assert.match(html,/待恢复 1005 个文件，本批 1000 个，成功后预计剩余 5 个/);
 assert.match(html,/返回复查报告/);
});

test("file attribute differences keep direction and sub-millisecond changes",()=>{
 const {run}=consoleUI();
 const html=run(`fileRows([{Path:"x",Kind:"file",Change:"content",Bytes:4,Modified:0,
  Previous:{Permissions:"0640",UID:0,GID:102,ModifiedUTC:"a<1>"},
  Attributes:{Permissions:"0600",UID:7,GID:102,ModifiedUTC:"a<2>"}}],new Set(),true)`);
 assert.match(html,/权限 0640 → 0600/);
 assert.match(html,/属主 UID 0 → 7/);
 assert.doesNotMatch(html,/属组 GID/);
 assert.match(html,/a&lt;1&gt; → a&lt;2&gt;/);
});

test("primary change filter includes all categories and totals",()=>{
 const {run}=consoleUI();
 const html=run(`changeOptions({metadata:0,type:3,added:1,content:105,deleted:2})`);
 assert.match(html,/全部变化 · 111 项/);
 assert.match(html,/内容变化 · 105 项/);
 assert.match(html,/属性变化 · 0 项/);
 assert.match(html,/类型变化 · 3 项/);
});

test("possible moves are escaped and show the opposite side",()=>{
 const {run}=consoleUI();
 const html=run(`matchedPath({Change:"added",MatchedPath:"<old>"})`);
 assert.match(html,/基准路径 &lt;old&gt;/);
 assert.equal(run(`matchedPath({Change:"deleted"})`),"");
});

test("an old unauthorized dashboard response cannot clear a fresh session",async()=>{
 const {run}=consoleUI();
 run('dialog.close=()=>{};data=null;var release;fetch=()=>new Promise(resolve=>{release=resolve});var earlier=api("dashboard").catch(e=>e.status)');
 run('generation++;data={me:{Name:"new",CSRF:"fresh"}};release({ok:false,status:401,text:async()=>"请登录"})');
 assert.equal(await run("earlier"),401);
 assert.equal(run("data?.me.Name"),"new");
 run('fetch=async()=>({ok:false,status:401,text:async()=>"请登录"})');
 assert.equal(await run('api("me").catch(e=>e.status)'),401);
 assert.equal(run("data"),null);
});
test("pool-limited restore navigation and escaped grant labels",()=>{
 const {run,html,nav}=consoleUI();
 run('data.me={Role:"restorer",Name:"reader",Scope:"replica:first:copy"};data.poolOnly=true;data.scopeReplica=[{target:"<mirror>"}];data.destinations=[{type:"隔离目录"}];page="versions";render()');
 assert.match(html(),/副本 &lt;mirror&gt;/);
 assert.match(html(),/从异地副本恢复/);
 assert.doesNotMatch(html(),/<mirror>|备份版本 · 第/);
 assert.doesNotMatch(nav(),/data-id="pool"/);
 run('data.me.Scope="primary:first:cold";page="home";render()');
 assert.match(html(),/主池 cold/);
 assert.doesNotMatch(html(),/无法读取存储池容量|最近一次备份/);
 assert.doesNotMatch(run('resourceOptions(data,"restorer")'),/<demo>/);
});

test("operator grants list jobs without pool grants and hide creation for a single job",()=>{
 const {run}=consoleUI();
 run('data.replicas=[{id:"offsite",job:"first"}];data.primaries=["cold"]');
 const options=run('resourceOptions(data,"operator")');
 assert.match(options,/job:first/);
 assert.match(options,/&lt;demo&gt; · 单个任务/);
 assert.doesNotMatch(options,/primary:|replica:|<demo>/);
 assert.match(run('resourceOptions(data,"restorer")'),/replica:first:offsite/);
 run('data.me={Role:"operator",Scope:"job:first"};data.hosts=[{id:"files"}];page="jobs";render()');
 assert.doesNotMatch(run('$("#actions").innerHTML'),/新建任务/);
 run('data.me.Scope="files";render()');
 assert.match(run('$("#actions").innerHTML'),/新建任务/);
});

test("account changes distinguish uncertain delivery from validation errors",()=>{
 const {run}=consoleUI();
 for(const status of [400,403,409,429])assert.equal(run(`accountFailure({status:${status}},false)`),"");
 for(const status of [408,500,503,undefined])assert.match(run(`accountFailure({status:${status}},false)`),/避免重复提交/);
 assert.match(run('accountFailure(new Error("timeout"),true)'),/重新登录/);
});

test("replication detail keeps progress, readback warnings and past failures separate",()=>{
 const {run}=consoleUI();
 run(`globalThis.detail={copy:{id:"7",name:"<first>",target:"mirror",origin:"source",state:"running",phase:"上传 100%",attempts:"2",bytes:"4096"},attempts:[
 {attempt:"2",kind:"verify",state:"running",phase:"目标读回",rate:"64",hours:"4",result:""},
 {attempt:"1",kind:"copy",state:"failed",phase:"上传 100%",rate:"0",hours:"2",result:"<读回失败>"}]}`);
 const body=run('copyDetailHTML(detail)');
 assert.match(body,/第 2 次 · 复核/);
 assert.match(body,/64 KiB\/s/);
 assert.match(body,/&lt;读回失败&gt;/);
 assert.doesNotMatch(body,/<first>|<读回失败>|成功/);
 run('detail.copy.state="succeeded";detail.copy.warningSince="120";detail.attempts=[]');
 const legacy=run('copyDetailHTML(detail)');
 assert.match(legacy,/待整版复核/);
 assert.match(legacy,/早期记录/);
 assert.doesNotMatch(legacy,/成功/);
});

function logUI(){
 const {run}=consoleUI();
 run(`page="events";data.me.CSRF="session";globalThis.setTimeout=()=>{};
 dialog.showModal=()=>dialog.open=true;
 dialog.close=()=>{dialog.open=false;dialog.onclose()};
 const openLog=id=>document.click({target:{closest:()=>({dataset:{do:"log",id}})}});
 const replies=[];
 api=async path=>path==="me"?data.me:new Promise((resolve,reject)=>replies.push({resolve,reject}));`);
 return run;
}

test("a slow initial log response cannot hide a failure returned by polling",async()=>{
 const run=logUI();
 const initial=run('openLog("A")');
 const poll=run('checkEventSession(generation)');
 await new Promise(resolve=>setImmediate(resolve));
 run('replies[1].resolve([{message:"校验失败"},{message:"传输 100%"}])');
 await poll;
 run('replies[0].resolve([{message:"传输 100%"}])');
 await initial;
 assert.match(run('$("#detail").innerHTML'),/校验失败/);
});

test("log responses and errors stay with the original dialog and session",async()=>{
 const run=logUI();
 const first=run('openLog("A")'),other=run('dialog.close();openLog("B")'),current=run('dialog.close();openLog("A")');
 run('replies[2].resolve([{message:"current"}])');
 await current;
 run('replies[1].reject(Object.assign(Error("old error"),{status:403}));replies[0].resolve([{message:"old"}])');
 await Promise.all([first,other]);
 assert.match(run('$("#detail").innerHTML'),/current/);
 assert.equal(run('$("#dialogError").textContent'),"");
 assert.notEqual(run('$("#toast").textContent'),"old error");
 const stale=run('dialog.close();openLog("A")');
 run('data.me.CSRF="new";replies[3].resolve([{message:"old session"}])');
 await stale;
 assert.doesNotMatch(run('$("#detail").innerHTML'),/old session/);
 const closed=run('dialog.close();openLog("B")');
 run('dialog.close();replies[4].reject(Error("after close"))');
 await closed;
 assert.notEqual(run('$("#toast").textContent'),"after close");
});

test("log reconnect marks the stale content and revocation removes it",async()=>{
 const run=logUI();
 await run('api=async()=>[{message:"传输 100%"}];openLog("A")');
 await run('page="runs";api=async()=>{throw Error("offline")};refresh()');
 assert.match(run('$("#dialogError").textContent'),/上次获取的日志/);
 await run('api=async path=>path.startsWith("dashboard")?data:[{message:"传输 100%"}];refresh()');
 assert.equal(run('$("#dialogError").textContent'),"");
 await run('page="events";api=async()=>{throw Error("offline")};checkEventSession(generation)');
 assert.match(run('$("#dialogError").textContent'),/重连/);
 await run('api=async path=>{if(path==="me")return data.me;throw Error("offline")};checkEventSession(generation)');
 assert.match(run('$("#dialogError").textContent'),/重连/);
 assert.match(run('$("#detail").innerHTML'),/传输 100%/);
 await run('api=async path=>path==="me"?data.me:[{message:"校验失败"}];checkEventSession(generation)');
 assert.equal(run('$("#dialogError").textContent'),"");
 assert.match(run('$("#detail").innerHTML'),/校验失败/);
 await run('api=async path=>{if(path==="me")return data.me;throw Object.assign(Error("denied"),{status:403})};checkEventSession(generation)');
 assert.equal(run('$("#detail").innerHTML'),"");
 assert.match(run('$("#dialogError").textContent'),/权限/);
});

test("an older detail request cannot obscure an unconfirmed retry on reconnect",async()=>{
 for(const copy of [false,true]){
  const {run}=consoleUI();
  run(`globalThis.setTimeout=()=>{};dialog.open=true;page="runs";
   const copy=${copy},retry=()=>document.click({target:{closest:()=>({dataset:{do:copy?"copy-retry":"run-again",id:copy?"1":"first"}})}});
   runWatch={id:"1",job:"first",copy,session:data.me.CSRF};
   let rejectDetail,posts=0;
   api=async(path,method)=>{
    if(method==="POST"){posts++;throw Error("lost response")}
    if(path.startsWith("dashboard"))throw Error("offline");
    return new Promise((_,reject)=>rejectDetail=reject);
   }`);
  const delayed=run("updateRunDetail(runWatch)");
  await run("retry()");
  const notice=run('$("#dialogError").textContent');
  assert.match(notice,/未确认提交结果/);
  await run("refresh()");
  assert.equal(run('$("#dialogError").textContent'),notice);
  run('rejectDetail(Error("offline"))');
  await delayed;
  await run('api=async(path,method)=>{if(method==="POST")posts++;return data};refresh()');
  assert.match(run('$("#sync").textContent'),/更新于/);
  assert.equal(run('$("#dialogError").textContent'),notice);
  await run("retry()");
  assert.equal(run("posts"),1);
 }
});

test("revoked detail access still clears a pending retry dialog",async()=>{
 const {run}=consoleUI();
 run(`dialog.open=true;runWatch={id:"1",session:data.me.CSRF};
  $("#detail").innerHTML="previous";
  let rejectDetail;api=()=>new Promise((_,reject)=>rejectDetail=reject)`);
 const delayed=run("updateRunDetail(runWatch)");
 run('runWatch.submitting=true;rejectDetail(Object.assign(Error("denied"),{status:403}))');
 await delayed;
 assert.equal(run('$("#detail").innerHTML'),"");
 assert.match(run('$("#dialogError").textContent'),/权限/);
 assert.equal(run("runWatch"),null);
});

test("run timeline lists recorded stages and the available version after failure",()=>{
 const {run}=consoleUI();
 run(`globalThis.report={run:{id:"abc",state:"failed",actor:"ops",created:"10",started:"20",ended:"36",phase:"访问被拒绝"},attempts:[],
 stages:[{stage:"预检",started:"20",detail:"预检"},{stage:"传输",started:"23",detail:"传输 42% <private>"}],latest:{id:"old",dataTime:"9"}}`);
 const body=run('runDetailHTML(report)');
 assert.match(body,/执行阶段/);
 assert.match(body,/13 秒/);
 assert.match(body,/传输 42% &lt;private&gt;/);
 assert.match(body,/data-do="run-version" data-id="old"/);
 run('delete report.latest;delete report.stages');
 assert.match(run('runDetailHTML(report)'),/当前未找到可用/);
 assert.doesNotMatch(run('runDetailHTML(report)'),/执行阶段|run-version/);
});

test("manual rerun is scoped to writable active plans without pending retries",()=>{
 const {run}=consoleUI();
 run(`globalThis.report={run:{id:"failure",job:"first",state:"failed"},attempts:[]}`);
 const has=()=>run('runDetailHTML(report).includes("run-again")');
 assert.ok(has());
 run('data.me.Role="auditor"');assert.ok(!has());
 run('data.me.Role="operator";report.attempts=[{state:"queued"}]');assert.ok(!has());
 run('report.attempts=[];data.flows=[{job:"first",before:"restricted"}]');assert.ok(!has());
 run('data.flows=[];data.jobs[0].archived="1"');assert.ok(!has());
 run('data.jobs[0].archived="0"');assert.ok(has());
});

test("paused replication blocks work in the list and preserves existing actions",()=>{
 const {run,html}=consoleUI();
 run(`page="copies";data.copies=["waiting","failed","succeeded","queued"].map((state,i)=>({id:String(i+1),job:"first",name:"one",target:"vault",state,enabled:"0",phase:"",attempts:"1"}));render()`);
 assert.match(html(),/复制任务已暂停/);
 assert.doesNotMatch(html(),/data-do="(?:retry|recheck)"/);
 assert.match(html(),/data-do="abandon"/);
 assert.match(html(),/data-do="copy-detail"/);
 assert.match(run('copyDetailActions(data.copies[3])'),/继续受保护/);
 assert.doesNotMatch(html(),/<progress/);
 assert.equal(run('activeCopy(data.copies[3])'),false);
 assert.equal(run('activeCopy({state:"running",enabled:"0"})'),true);
 assert.match(run('copyDetailActions({enabled:"0",state:"running"})'),/本次执行会继续/);
 run('data.copies.forEach(c=>c.enabled="1");render()');
 assert.match(html(),/<progress/);
 assert.match(html(),/立即复制/);
 assert.match(html(),/重试原版本/);
 assert.match(html(),/复核副本/);
 run('data.copies[2].busy="1";render()');
 assert.match(html(),/副本占用中/);
 assert.doesNotMatch(html(),/data-do="recheck"/);
});

test("copy retry distinguishes a failed upload from a failed recheck",()=>{
 const {run}=consoleUI();
 run('globalThis.item={id:"3",state:"failed",checked:"0",enabled:"1"}');
 assert.match(run("copyDetailActions(item)"),/重试原版本/);
 run('item.checked="123";data.me.Role="operator"');
 assert.match(run("copyDetailActions(item)"),/重试复核/);
 run('data.me.Role="auditor"');
 assert.doesNotMatch(run("copyDetailActions(item)"),/copy-retry/);
 run('data.me.Role="admin";item.enabled="0"');
 assert.match(run("copyDetailActions(item)"),/任务已暂停/);
 assert.doesNotMatch(run("copyDetailActions(item)"),/copy-retry/);
 run('item.state="succeeded"');
 assert.equal(run("copyDetailActions(item)"),"");
});

test("only administrators with an isolated destination can look up another pool after a recheck fails",()=>{
 const {run}=consoleUI();
 run('globalThis.failed={state:"failed",id:"7",checked:"123",enabled:"1"}');
 const available=()=>run('copyDetailActions(failed).includes("copy-alternatives")');
 assert.ok(!available());
 run('data.destinations=[{type:"隔离目录"}]');assert.ok(available());
 run('data.me.Role="operator"');assert.ok(!available());
 run('data.me.Role="admin";failed.checked="0"');assert.ok(!available());
});

test("capacity charts exclude future and invalid readings and explain forecast resets",()=>{
 const {run}=consoleUI();
 const chart=run(`volumeChart({at:2000000,trend:[
  {at:"1992000",poolTotal:"100",poolFree:"20"},
  {at:"2000001",poolTotal:"100",poolFree:"1"},
  {at:"1999999",poolTotal:"100",poolFree:""},
  {at:"1999999",poolTotal:"18446744073709551616",poolFree:"1"},
  {at:"1999999",poolTotal:"1000000000000000000",poolFree:"1000000000000000001"},
  {at:"bad",poolTotal:"100",poolFree:"0"},
  {at:"1999900",poolTotal:"1e2",poolFree:"1"}
 ]},"pool","默认主池")`);
 assert.match(chart,/1 个采样点 · 最高使用率 80.0%/);
 assert.match(chart,/最近有效采样 .*已超过 2 小时/);
 assert.doesNotMatch(chart,/critical|NaN/);
 const report=run(`forecastTable({Samples:2,First:3600,Last:7200,Total:800,Free:200,Status:"连续采样不足",ResetReason:"文件系统已变更<img>"})`);
 assert.match(report,/文件系统已变更&lt;img&gt; · 从 .* 重新统计/);
 assert.doesNotMatch(report,/<img>|约 \d+ 天/);
});

test("capacity trend labels stay on the same side of each threshold as the bar",()=>{
 const {run}=consoleUI();
 for(const [total,free,expected,level] of [
  ["10000","2004","79.9","normal"],
  ["10000","2000","80.0","warning"],
  ["10000","504","94.9","warning"],
  ["10000","500","95.0","critical"],
  ["1000000000000000000","50000000000000001","94.9","warning"],
  ["10000","1","99.9","critical"],
  ["10000","0","100.0","critical"]
 ]){
  const chart=run(`volumeChart({at:2000000,trend:[{at:"1999999",poolTotal:"${total}",poolFree:"${free}"}]},"pool","默认主池")`);
  assert.ok(chart.includes("最高使用率 "+expected+"%"),chart);
  assert.ok(chart.includes("已用 "+expected+"%"),chart);
  assert.ok(chart.includes('class="'+level+'"'),chart);
 }
});

test("older restore records stay reachable through independent paging, refresh and rollback",async()=>{
 const {run,html}=consoleUI();
 run(`page="versions";historyQuery="job=first";historyCursors.push("v2");
  dialog.close=()=>dialog.open=false;dialog.showModal=()=>dialog.open=true;
  function setTimeout(){}
  const click=(op,id)=>document.click({target:{closest:()=>({dataset:{do:op,id}})}});
  const latest={...data,destinations:[{id:"safe"}],deliveries:[{id:"preview"}],nextDelivery:"9007199254740993",nextVersion:"v3"};
  const older={...latest,nextDelivery:"",deliveries:[{id:"older",target:"safe",canRollback:"true",state:"succeeded"}]};
  let stale,rollback;
  const paths=[];
  api=async(path,method,body)=>{
   paths.push(path);
   if(path==="restores/rollback"){
    rollback=body;
    older.deliveries=[{...older.deliveries[0],canRollback:"false",state:"reverted"}];
    return {id:body.ID,report:{State:"reverted"}};
   }
   return path.includes("deliveryBefore=")?older:latest;
  };
  data=latest;render()`);
 assert.match(html(),/data-do="nextDeliveries"/);
 assert.doesNotMatch(html(),/prevDeliveries|回退覆盖/);
 const delayed=run('const get=api;api=()=>new Promise(resolve=>stale=resolve);refresh()');
 await run('api=get;click("nextDeliveries")');
 run("stale(latest)");await delayed;
 const page2="dashboard?job=first&history=1&before=v2&deliveryBefore=9007199254740993";
 assert.equal(run("paths.at(-1)"),page2);
 assert.match(html(),/data-do="prevDeliveries"/);
 assert.doesNotMatch(html(),/nextDeliveries/);
 assert.match(html(),/data-do="rollback" data-id="older"/);
 await run('click("rollback","older")');
 await run(`const form=$("#applyRestore");form.querySelector=()=>({});form.elements.Confirm={value:"safe"};
  form.onsubmit({target:form,preventDefault(){}})`);
 assert.equal(run("rollback.ID"),"older");
 assert.equal(run("paths.at(-1)"),page2);
 assert.match(html(),/已回退/);
 assert.doesNotMatch(html(),/回退覆盖/);
 await run('click("nextVersions")');
 assert.equal(run("paths.at(-1)"),page2.replace("v2","v3"));
 await run('click("prevDeliveries")');
 assert.equal(run("paths.at(-1)"),"dashboard?job=first&history=1&before=v3");
 await run('click("nextDeliveries")');
 const pending=run('api=()=>new Promise(resolve=>stale=resolve);refresh()');
 run('signedOut();stale(older)');await pending;
 assert.equal(run('page="versions";historyPath()'),"dashboard?history=1&before=");
 assert.doesNotMatch(html(),/older/);
});

test("a successful preview returns only restore history to its first page",async()=>{
 const run=await openDeletedPath();
 run(`page="versions";historyCursors.push("v2");deliveryCursors.push("older");
  let refreshed;refresh=async()=>{refreshed=historyPath()};
  form.onsubmit({preventDefault(){}})`);
 await new Promise(setImmediate);
 assert.match(run('$("#detail").innerHTML'),/id="applyRestore"/);
 assert.equal(run("refreshed"),"dashboard?history=1&before=v2");
});

test("interrupted previews cannot roll back and replay reports only actual changes",()=>{
 const {run}=consoleUI();
 run('data.deliveries=[{id:"r",operation:"preview",policy:"replace",state:"interrupted",phase:"服务中断"}]');
 assert.doesNotMatch(run("deliveryTable()"),/回退覆盖/);
 run('data.deliveries[0].operation="apply"');
 assert.doesNotMatch(run("deliveryTable()"),/回退覆盖/);
 run('data.deliveries[0].canRollback="false"');
 assert.doesNotMatch(run("deliveryTable()"),/回退覆盖/);
 assert.match(run("deliveryTable()"),/详情/);
 run('data.deliveries[0].canRollback="true"');
 assert.match(run("deliveryTable()"),/回退覆盖/);
 run('Object.assign(data.deliveries[0],{operation:"rollback",state:"reverted",canRollback:"false",phase:"",result:JSON.stringify({Rollback:"work",Items:3,Written:0,Unchanged:3})})');
 assert.match(run("deliveryTable()"),/本次回退 0 项 · 已是原状 3 项/);
 assert.doesNotMatch(run("deliveryTable()"),/回退覆盖/);
 assert.match(run('reportHTML({Rollback:"work",Items:3,Written:1,Unchanged:2},"rollback")'),/本次回退 1 项 · 已是原状 2 项/);
 assert.doesNotMatch(run('reportHTML({Rollback:"work",Items:3,Written:3},"rollback")'),/已是原状/);
});

test("delivery detail clicks show the restart notice instead of the stored preview",async()=>{
 const {run}=consoleUI();
 await run(`dialog.showModal=()=>{dialog.open=true};
 const row={id:"old",target:"safe",operation:"preview",state:"interrupted",phase:"服务重启，请重新预览",
  result:JSON.stringify({State:"preview",Items:5,Written:0,Conflicts:2,Skipped:2,Details:["上次预览的冲突"]})};
 data.deliveries=[row];
 const details=()=>document.click({target:{closest:()=>({dataset:{do:"details",id:row.id}})}});
 details()`);
 const detail=()=>run('$("#detail").innerHTML');
 assert.match(detail(),/已中断/);
 assert.match(detail(),/服务重启，请重新预览/);
 assert.doesNotMatch(detail(),/上次预览的冲突|已写 0 项/);
 await run(`Object.assign(row,{operation:"apply",state:"partial",phase:"",result:JSON.stringify({State:"partial",Items:2,Written:1,Conflicts:1,Skipped:1,Details:["重名 · 跳过"]})});details()`);
 assert.match(detail(),/部分完成/);
 assert.match(detail(),/重名 · 跳过/);
});

test("primary restore history shows skipped entries and attribute differences alongside the outcome",()=>{
 const {run}=consoleUI();
 const partial=run(`data.deliveries=[{operation:"apply",state:"partial",phase:"",result:JSON.stringify({Written:4,Conflicts:0,Skipped:2})}];deliveryTable()`);
 assert.match(partial,/部分完成/);
 assert.match(partial,/已写 4 项 · 重名 0 项 · 跳过或属性差异 2 项/);
 const failed=run(`Object.assign(data.deliveries[0],{state:"failed",phase:"写入失败 <path>"});deliveryTable()`);
 assert.match(failed,/写入失败 &lt;path&gt;/);
 assert.match(failed,/跳过或属性差异 2 项/);
 assert.doesNotMatch(run(`data.deliveries=[{operation:"apply",state:"running",phase:"",result:""}];deliveryTable()`),/已写 0 项/);
});

test("download records and unconfirmed deliveries do not imply a confirmed zero writes",()=>{
 const {run}=consoleUI();
 const row={operation:"download",state:"succeeded",result:JSON.stringify({State:"succeeded",Written:0,Items:0,Bytes:0,Free:0,Conflicts:0,Skipped:0})};
 const table=run("data.deliveries=["+JSON.stringify(row)+"];deliveryTable()");
 assert.match(table,/下载/);
 assert.doesNotMatch(table,/已写 0 项/);
 const detail=run('reportHTML('+row.result+',"download")');
 assert.match(detail,/下载/);
 assert.doesNotMatch(detail,/已写 0 项|可用 0/);
 const failure=run('reportHTML({State:"failed",Error:"响应不完整 <agent>",Written:0,Items:0},"apply")');
 assert.match(failure,/响应不完整 &lt;agent&gt;/);
 assert.doesNotMatch(failure,/已写 0 项/);
 const preview=run('reportHTML({State:"preview",Items:3,Written:0,Conflicts:2,Skipped:2},"preview")');
 assert.match(preview,/重名 2 项/);
 assert.doesNotMatch(preview,/已写 0 项/);
});

test("restore preview distinguishes planned regular file replacements from skipped links",()=>{
 const {run}=consoleUI();
 const report={State:"preview",Items:101,Conflicts:101,Skipped:100,Written:0,Bytes:8,Free:4096,
  Details:Array(100).fill("重名 · 在线恢复跳过链接")};
 const render=()=>run('reportHTML('+JSON.stringify(report)+')');
 assert.doesNotMatch(render(),/计划覆盖/);
 report.Replacements=1;
 assert.match(render(),/计划覆盖 1 个普通文件/);
 assert.match(render(),/重名 101 项/);
 Object.assign(report,{Items:100,Conflicts:100,Replacements:0,Bytes:0});
 assert.match(render(),/计划覆盖 0 个普通文件/);
 report.State="failed";
 assert.doesNotMatch(render(),/已覆盖/);
});

test("restore details keep attribute warnings visible and escape names at the display limit",()=>{
 const {run}=consoleUI();
 const report={Items:106,Conflicts:105,Written:1,Skipped:106,Bytes:10,Free:2048,
  Details:['"资料/<b>" 属性差异 · 预期 0750 8:9，实际 0700 4:5',...Array(99).fill('重名 · 跳过')]};
 const html=run('reportHTML('+JSON.stringify(report)+',"apply")');
 assert.match(html,/重名 105 项 · 已写 1 项 · 跳过或属性差异 106 项/);
 assert.match(html,/最多显示 100 条提示/);
 assert.match(html,/资料\/&lt;b&gt;.*属性差异 · 预期 0750 8:9，实际 0700 4:5/);
 assert.doesNotMatch(html,/<b>/);
 report.Details.pop();
 assert.doesNotMatch(run('reportHTML('+JSON.stringify(report)+',"apply")'),/最多显示/);
});

test("copy history separates successful publication from current drill availability",()=>{
 const {run,html}=consoleUI();
 run(`page="copies";
 data.replicas=[{job:"first",id:"r",target:"vault",enabled:"1",sourceOrigin:"new",sourceState:"succeeded",latestOrigin:"old",sourceIssue:"副本已申请清理",pending:"0",bytes:"0"}];
 data.copies=[{id:"2",job:"first",target:"vault",origin:"new",name:"docs",state:"succeeded",attempts:"1",checked:"123",busy:"1",unavailable:"副本已申请清理",phase:"已发布"}];
 render()`);
 assert.match(html(),/最新版本 · 副本已申请清理/);
 assert.match(html(),/暂不可用于演练 · 副本已申请清理/);
 assert.doesNotMatch(html(),/最新版本已读回通过/);
 const detail=run('copyDetailHTML({copy:{...data.copies[0],unavailable:"配置 <变更>"},attempts:[]})');
 assert.match(detail,/暂不可用于演练 · 配置 &lt;变更&gt;/);
 assert.match(detail,/上次读回通过/);
 run('Object.assign(data.replicas[0],{sourceIssue:"",latestOrigin:"",unavailable:"目标池配置缺失或已变化"});focusList="replica-alert";render()');
 assert.match(html(),/目标池配置缺失或已变化/);
 assert.doesNotMatch(html(),/最新版本已读回通过/);
 assert.match(run('replicaHealth({latestState:"queued",lastChecked:"123"})'),/复核待完成/);
 run('data.health={Risks:[]};data.replicas=[{latest:"123",latestState:"queued",drillable:"0"}]');
 assert.match(run("healthPanel(false)"),/暂无可演练版本/);
 run('data.replicas[0].drillable="1"');
 assert.doesNotMatch(run("healthPanel(false)"),/暂无可演练版本/);
});

test("an unconfirmed restore selection is never displayed as a whole version",()=>{
 const {run}=consoleUI();
 for(const state of ["failed","interrupted","stopped","succeeded","partial","queued","running","canceled"]){
  const html=run(`archiveReportHTML({Run:{state:"${state}"},Scope:null,ScopeUnconfirmed:true,RetryAvailable:false})`);
  assert.match(html,/无法核对原恢复范围/);
  assert.doesNotMatch(html,/整个版本|整版|原池重试|换池重试|按原范围/);
 }
});

test("rollback confirmation identifies one restore and hides unconfirmed counts",async()=>{
 const {run}=consoleUI();
 await run(`dialog.showModal=()=>dialog.open=true;
 const row={id:"run-2",target:"same",origin:"v-2",state:"interrupted",operation:"rollback",canRollback:"true",
  phase:"未确认结果 <检查>",result:JSON.stringify({Written:3,Rollback:"work",Unchanged:1})};
 data.deliveries=[{...row,id:"run-1",origin:"v-1"},row];
 const click=op=>document.click({target:{closest:()=>({dataset:{do:op,id:row.id}})}});
 click("rollback")`);
 const detail=()=>run('$("#detail").innerHTML');
 for(const op of ["rollback","details"]){
  await run('click("'+op+'")');
  assert.match(detail(),/恢复 ID[^<]*run-2/);
  assert.match(detail(),/源版本[^<]*v-2/);
  assert.match(detail(),/未确认结果 &lt;检查&gt;/);
  assert.doesNotMatch(detail(),/run-1|v-1|本次回退 3 项/);
 }
 assert.doesNotMatch(run("deliveryTable()"),/本次回退 3 项/);
});

test("a refreshed rollback record must be confirmed again before submission",async()=>{
 for(const change of ['row.canRollback="false"','row.operation="rollback";row.state="failed"','row.result="changed"','row.origin="another"','data.deliveries=[]']){
  const {run}=consoleUI();
  await run(`dialog.showModal=()=>dialog.open=true;dialog.close=()=>dialog.open=false;
   const row={id:"run",target:"same",origin:"v",state:"interrupted",operation:"apply",canRollback:"true"};
   data.deliveries=[row];let submitted=0;
   refresh=async()=>{};toast=()=>{};api=async()=>{submitted++;return {report:{State:"reverted"}}};
   document.click({target:{closest:()=>({dataset:{do:"rollback",id:row.id}})}})`);
  await run(`${change};
   const form=$("#applyRestore");form.isConnected=true;form.querySelector=()=>({});form.elements.Confirm={value:"same"};
   form.onsubmit({target:form,preventDefault(){}})`);
  assert.equal(run("submitted"),0,change);
  assert.equal(run("dialog.open"),true);
  assert.match(run('$("#dialogError").textContent'),/恢复记录已变化/);
 }
});
