"use strict";

const retainFields={Recent:"最近份数",Days:"自然日",Weeks:"自然周",Months:"自然月",Years:"自然年"};
const retainDefaults={Recent:7,Days:0,Weeks:4,Months:12,Years:3};

function routeFields(channels,current=null){
 const names=Object.keys(channels).sort(),missing=(current||[]).filter(id=>!names.includes(id));
 return `<label>告警与恢复通知<select name="RouteMode">
 <option value="all">跟随系统 · 所有已配置渠道</option>
 <option value="local" ${current?.length===0?"selected":""}>仅站内告警</option>
 ${names.length||missing.length?'<option value="selected" '+(current?.length?"selected":"")+'>指定渠道</option>':""}
 </select></label><div data-channels hidden>
 ${names.map(id=>`<label class="route-check"><input type="checkbox" name="Route" value="${esc(id)}" ${current?.includes(id)?"checked":""}>${esc(id)} · ${esc(channels[id])}</label>`).join("")}
 ${missing.length?'<p class="alert">以下渠道已移除，请重新选择 · '+esc(missing.join("、"))+'</p>':""}</div>
 <p class="hint">站内告警始终保留。${names.length?"外部通知包含任务告警及对应的恢复消息。":"系统暂未配置外部渠道。"}</p>`;
}
function bindRouteFields(form){
 const mode=form.elements.RouteMode;
 mode.onchange=()=>{form.querySelector("[data-channels]").hidden=mode.value!=="selected"};
 mode.onchange();
}
function selectedRoutes(fields){
 if(fields.get("RouteMode")==="local")return [];
 if(fields.get("RouteMode")!=="selected")return null;
 const routes=fields.getAll("Route");
 if(!routes.length)throw Error("请至少选择一个通知渠道");
 return routes;
}
function jobNotifications(id){
 const rows=(data.jobRoutes||[]).filter(r=>r.job===id);
 const current=rows.length?rows.map(r=>r.route).filter(Boolean):null;
 show("任务通知 · "+data.jobs.find(j=>j.id===id).name,
  '<form id="jobNotifications">'+routeFields(data.channels||{},current)+
  '<p class="hint">已排队的消息继续投递。服务重启时会按当前设置补发未关闭的告警。</p><button class="primary">保存通知设置</button></form>');
 const form=$("#jobNotifications"),submit=form.querySelector("button");
 bindRouteFields(form);
 form.onsubmit=async e=>{
  e.preventDefault();submit.disabled=true;
  try{
   const Routes=selectedRoutes(new FormData(form));
   await api("jobs/"+id+"/notifications","PUT",{Setup:{Routes}});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("通知设置已保存")}
  }catch(err){if(form.isConnected)$("#dialogError").textContent=err.message}
  finally{submit.disabled=false}
 };
}

function planFields(o={}){
 const names=data?.primaries||[];
 return `<label>本地主池<select name="Primary"><option value="">默认主池</option>
 ${names.map(n=>'<option value="'+esc(n)+'" '+(n===o.Primary?"selected":"")+'>'+esc(n)+'</option>').join("")}</select></label>
 <p class="hint">换池后首次备份重新传输文件，历史版本保留在原池。</p>
 <label>排除规则（每行一条）<textarea rows="4" name="Exclude" placeholder="/cache/&#10;*.tmp">${esc((o.Exclude||[]).join("\n"))}</textarea></label>
 <p class="hint">普通目录支持 rsync 排除模式。样本预览仅支持本机目录，最多展示各 10 条。</p>
 <button type="button" id="sampleRules">预览采集样本</button><div id="ruleSamples" role="status"></div>
 <div class="rules"><label>限速 KiB/s<input name="RsyncKiB" type="number" min="0" max="1048576" value="${esc(o.RsyncKiB||0)}"></label>
 <label>超时（小时）<input name="BackupHours" type="number" min="0" max="168" value="${esc(o.BackupHours||0)}"></label></div>
 <p class="hint">0 沿用全局设置。rsync 速率同时受全局上限约束。</p>`;
}
function planValues(f){
 return {Primary:f.get("Primary")||"",Exclude:(f.get("Exclude")||"").split(/\r?\n/).filter(Boolean),RsyncKiB:Number(f.get("RsyncKiB")||0),BackupHours:Number(f.get("BackupHours")||0)};
}
function planInfo(o){
 if(!o)return "";
 return "<p>主池 · "+esc(o.Primary||"默认主池")+"<small>限速 "+(o.RsyncKiB?esc(o.RsyncKiB)+" KiB/s":"跟随全局")+" · 超时 "+(o.BackupHours?esc(o.BackupHours)+" 小时":"跟随全局")+"</small></p>"+
 (o.Exclude?.length?"排除规则<ul>"+o.Exclude.map(x=>"<li>"+esc(x)+"</li>").join("")+"</ul>":"");
}
function bindSample(form,host){
 const btn=form.querySelector("#sampleRules"),out=form.querySelector("#ruleSamples");
 if(!btn||!out)return;
 let seq=0;
 form.addEventListener("input",()=>{seq++;out.textContent=""});
 btn.onclick=async()=>{
  const request=++seq;
  btn.disabled=true;out.textContent="扫描样本中…";
  try{
   const r=await api("jobs/sample","POST",{Host:host||form.elements.Host.value,Options:planValues(new FormData(form))});
   if(seq!==request||!form.isConnected)return;
   const list=items=>items?.length?"<ul>"+items.map(x=>"<li>"+esc(x)+"</li>").join("")+"</ul>":"<p>暂无样本</p>";
   out.innerHTML="<h3>将采集</h3>"+list(r.Included)+"<h3>已排除</h3>"+list(r.Excluded)+(r.Truncated?"<small>仅展示部分扫描结果</small>":"");
  }catch(e){if(seq===request)out.textContent=e.message}
  finally{btn.disabled=false}
 };
}
async function planOptionsEditor(id){
 const view=await api("jobs/"+id+"/lifecycle");
 if(!data)return;
 if(view.Busy||view.Config.Archived)throw Error("请等待任务结束或解除归档");
 show("采集设置 · "+view.Config.Name,'<form id="planOptions">'+planFields(view.Config.Options)+'<button class="primary">保存采集设置</button></form>');
 const form=$("#planOptions"),submit=form.querySelector("button.primary");
 bindSample(form,view.Config.Host);
 form.onsubmit=async e=>{
  e.preventDefault();
  const Options=planValues(new FormData(form));
  if(Options.Primary!==view.Config.Options.Primary&&!confirm("确认切换主池？下次备份将重新传输文件，历史版本保留在原池。"))return;
  submit.disabled=true;
  try{
   await api("jobs/"+id+"/options","PUT",{Token:view.Token,Options});
   if(form.isConnected&&dialog.open){dialog.close();await refresh();toast("采集设置已保存")}
  }catch(e){if(form.isConnected)$("#dialogError").textContent=e.message}
  finally{submit.disabled=false}
 };
}

function wizardSteps(hosts,admin,targets,channels,routes=null){
 const choices=hosts.map(h=>`<option value="${esc(h.id)}">${h.group?esc(h.group)+" / ":""}${esc(h.name)} · ${esc(h.type)}</option>`).join("");
 const steps=[
  ["选择来源",`<label>任务名称<input name="Name" required maxlength="40" placeholder="例如 财务档案每日备份"></label>
   <label>来源主机<select name="Host" required>${choices}</select></label>
   <p id="wizardSource" class="hint"></p><p class="hint">备份方式由来源类型决定。每次成功后在主池发布一个可恢复版本。</p>${admin?planFields():""}`],
  ["执行计划",`<label>自动执行<select name="Enabled"><option value="no">停用 · 先手动备份</option><option value="yes">启用 · 按计划运行</option></select></label>
   <label>常用计划<select name="Preset"><option value="0 2 * * *">每天 02:00</option><option value="0 */6 * * *">每 6 小时</option><option value="0 2 * * 1">每周一 02:00</option><option value="">自定义</option></select></label>
   <label>五段 Cron（分 时 日 月 周）<input name="Cron" required maxlength="120" value="0 2 * * *"></label>
   <label>计划时区<input name="Zone" required maxlength="64" value="Asia/Shanghai"></label>`]
 ];
 if(admin){
  steps.push(["版本保留",`<label>主池自动清理<select name="Cleanup"><option value="no">停用 · 保留全部版本</option><option value="yes">启用 · 按以下规则保留</option></select></label>
   <div class="rules">${Object.entries(retainFields).map(([key,name])=>`<label>${name}<input type="number" min="0" max="9999" required name="${key}" value="${retainDefaults[key]}"></label>`).join("")}</div>
   <p class="hint">按计划时区合并各项保留规则。开启清理后，候选版本至少保留 24 小时。尚未完成复制的版本受到保护。</p>`]);
  steps.push(["副本与通知",`<label>独立复制目标<select name="Target"><option value="">仅备份到主池</option>${targets.map(targetOption).join("")}</select></label>
   ${targets.length?"":'<p class="hint">需要副本时，请先登记并测试目标池。</p>'}
   <div id="copyOptions" hidden><label>复制计划（沿用主任务时区）<input name="CopyCron" maxlength="120" placeholder="留空则发布后复制，或填写五段 Cron"></label>
   <label>副本定期复核<select name="Recheck"><option value="no">仅手动复核</option><option value="yes">每 30 天全量复核</option></select></label>
   <p class="hint">每次复制都要全量读回校验，可能产生远端流量费用。</p></div>
   ${routeFields(channels,routes)}`]);
 }
 steps.push(["确认创建",""]);
 return steps;
}

function wizardPayload(fields,admin,targets){
 const body={Name:fields.get("Name").trim(),Host:fields.get("Host"),Cron:fields.get("Cron").trim(),Zone:fields.get("Zone").trim(),Enabled:fields.get("Enabled")==="yes",Setup:{}};
 if(admin){
  body.Setup.Options=planValues(fields);
  body.Policy={Enabled:fields.get("Cleanup")==="yes"};
  for(const key in retainFields)body.Policy[key]=Number(fields.get(key));
  body.Setup.Routes=selectedRoutes(fields);
  const id=fields.get("Target");
  if(id){
   const target=targets.find(t=>t.id===id);
   if(!target)throw Error("请重新选择副本目标");
   body.Target=id;body.Token=target.pool;
   body.Recheck=fields.get("Recheck")==="yes";
   body.Setup.CopyCron=fields.get("CopyCron").trim();
  }
 }
 return body;
}

function wizardReview(body,info,host,target){
 const times=items=>"<ol>"+items.map(t=>"<li>"+esc(t)+"</li>").join("")+"</ol>";
 const routes=body.Setup.Routes,policy=body.Policy;
 return `<section class="review"><h2>${esc(body.Name)}</h2>
 <p>${esc(host.name)} · ${esc(host.type)}<small>上次检查 · ${esc(info.probe||"未检查")} ${when(info.checked)}</small></p>
 ${planInfo(body.Setup.Options)}<p>主池剩余 ${size(info.capacity.Pool.Free)}<small>${esc(info.repo)}</small></p>
 ${[info.capacity.Pool,info.capacity.Control].map(v=>v.Message?'<p class="alert">'+esc(v.Message)+'</p>':"").join("")}
 <h3>${body.Enabled?"自动执行":"计划停用，启用后预计执行"} · ${esc(body.Zone)}</h3>
 <small>${esc(body.Cron)}</small>${times(info.times)}
 <p>${policy?.Enabled?"开启自动清理":"自动清理停用，保留全部版本"}
 ${policy?"<small>"+Object.entries(retainFields).map(([k,v])=>v+" "+policy[k]).join(" · ")+"</small>":""}</p>
 ${target?`<p>副本 → ${esc(target.label||target.id)} · ${esc(target.status)}
 <small>${esc(target.pool)}</small>每次复制全量读回 · ${body.Recheck?"每 30 天复核":"手动复核"}</p>
 ${body.Setup.CopyCron?"复制窗口 · "+esc(body.Setup.CopyCron)+times(info.copyTimes):"主池发布后复制"}`:"<p>仅备份到主池</p>"}
 <p>通知 · ${routes==null?"跟随系统":routes.length?esc(routes.join("、")):"仅站内"}</p></section>`;
}

function jobWizard(){
 const hosts=data.hosts,admin=data.me.Role==="admin",targets=(data.targets||[]).filter(t=>t.selectable==="true");
 const steps=wizardSteps(hosts,admin,targets,data.channels||{}),last=steps.length-1;
 show("新建备份任务",`<form id="jobWizard" novalidate>
  <div class="wizard-steps" aria-live="polite">${steps.map(([title],i)=>`<span>${i+1} · ${title}</span>`).join("")}</div>
  ${steps.map(([,html])=>'<section data-step hidden>'+html+'</section>').join("")}
  <div class="wizard-actions"><button type="button" id="wizardBack">上一步</button><button class="primary" type="submit">下一步</button></div>
 </form>`);
 const form=$("#jobWizard"),panels=form.querySelectorAll("[data-step]"),labels=form.querySelectorAll(".wizard-steps span");
 const f=form.elements,back=$("#wizardBack"),next=form.querySelector("button.primary");
 let step=0,confirmed=null;
 const move=index=>{
  step=index;$("#dialogError").textContent="";
  panels.forEach((p,i)=>{p.hidden=i!==step;labels[i].classList.toggle("current",i===step)});
  back.hidden=step===0;
  next.textContent=step===last?(confirmed.Enabled?"确认创建并启用":"确认创建 · 计划停用"):step===last-1?"预览配置":"下一步";
  dialog.scrollTop=0;
 };
 f.Host.onchange=()=>{
  const h=hosts.find(h=>h.id===f.Host.value);
  $("#wizardSource").textContent="上次检查 · "+(h?.probe||"未检查");
 };
 f.Host.onchange();
 f.Preset.onchange=()=>{if(f.Preset.value)f.Cron.value=f.Preset.value;else f.Cron.focus()};
 f.Cron.oninput=()=>{f.Preset.value=Array.from(f.Preset.options).some(o=>o.value===f.Cron.value)?f.Cron.value:""};
 if(admin){
  bindRouteFields(form);
  bindSample(form);
  f.Target.onchange=()=>{$("#copyOptions").hidden=!f.Target.value};
 }
 back.onclick=()=>{confirmed=null;move(step-1)};
 form.onsubmit=async e=>{
  e.preventDefault();
  if(next.disabled)return;
  for(const el of panels[step].querySelectorAll("input,select"))if(!el.reportValidity())return;
  if(step<last-1){move(step+1);return}
  next.disabled=back.disabled=true;
  const panel=panels[step];
  panel.inert=true;
  try{
   if(step!==last){
    const body=wizardPayload(new FormData(form),admin,targets);
    const info=await api("jobs/preview","POST",body);
    if(!form.isConnected||!dialog.open)return;
    panels[last].innerHTML=wizardReview(body,info,hosts.find(h=>h.id===body.Host),targets.find(t=>t.id===body.Target));
    confirmed=body;move(last);return;
   }
   await api("jobs","POST",confirmed);
   if(!form.isConnected||!dialog.open)return;
   dialog.close();page="jobs";focusList="";await refresh();
   toast(confirmed.Enabled?"任务已创建，自动执行已启用":"任务已创建，可手动执行首次备份");
  }catch(err){if(form.isConnected&&dialog.open)$("#dialogError").textContent=err.message}
  finally{next.disabled=back.disabled=panel.inert=false}
 };
 move(0);
}
