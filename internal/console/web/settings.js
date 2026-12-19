"use strict";

const settingFields=[
 ["Concurrency","并发模式",1,2],
 ["RsyncKiB","rsync 限速（KiB/s）",0,1048576],
 ["CopyKiB","副本限速（KiB/s）",0,1048576],
 ["BackupHours","主备份超时（小时）",1,168],
 ["CopyHours","副本超时（小时）",1,168],
 ["EventDays","运行事件保留（天）",0,3650]
];
function settingValue(key,n){
 if(key==="Concurrency")return n===1?"主备份与复制串行":"主备份与复制各一项";
 if(key==="EventDays")return n?n+" 天":"不按天清理";
 if(key.endsWith("KiB"))return n?n+" KiB/s":"不限速";
 return n+" 小时";
}

function settingsPage(history){
 const current=history[0];
 const active=current.Values;
 const rows=history.map(v=>{
  const x=v.Values;
  const same=settingFields.every(([k])=>x[k]===active[k]);
  return ["#"+v.ID+"<small>"+(v.Origin?"回退自 #"+v.Origin:"")+"</small>",
   esc(v.Actor)+"<small>"+when(v.At)+"</small>",settingValue("Concurrency",x.Concurrency),
   settingValue("RsyncKiB",x.RsyncKiB)+"<small>"+settingValue("CopyKiB",x.CopyKiB)+"</small>",
   x.BackupHours+" / "+x.CopyHours+" 小时",settingValue("EventDays",x.EventDays),
   v===current?'<span class="tag ready">生效中</span>':same?"与当前相同":button("settings-revert","预览回退",v.ID)];
 });
 return table("当前运行配置 · #"+current.ID,["项目","生效值","适用范围"],[
  ["并发模式",settingValue("Concurrency",active.Concurrency),"主仓库最多同时执行一个备份"],
  ["主备份限速",settingValue("RsyncKiB",active.RsyncKiB),"rsync 文件传输，数据库导出除外"],
  ["副本限速",settingValue("CopyKiB",active.CopyKiB),"按分卷控制平均速度，含传输和目标读回"],
  ["主备份 / 副本超时",active.BackupHours+" / "+active.CopyHours+" 小时","从开始执行起计时，含校验阶段"],
  ["运行事件",settingValue("EventDays",active.EventDays),"仅清理已结束的主备份事件，保留运行结果和审计"]
 ])+'<p class="hint">新配置用于之后开始执行的任务。回退会创建新版本，无法找回已经清理的事件。</p>'+
 table("配置历史 · 最近 20 次",["版本","操作人 / 时间","并发模式","主备份 / 副本限速","超时","事件保留","操作"],rows);
}

function settingsEditor(id){
 const base=data.settings[0];
 const rollback=Boolean(id);
 const inputs=settingFields.map(([key,label,min,max])=>{
  const value=base.Values[key];
  if(key==="Concurrency")return '<label>'+label+'<select name="'+key+'">'+[1,2].map(n=>'<option value="'+n+'" '+(n===value?"selected":"")+'>'+settingValue(key,n)+'</option>').join("")+'</select></label>';
  return '<label>'+label+'<input required type="number" name="'+key+'" min="'+min+'" max="'+max+'" value="'+value+'"></label>';
 }).join("");
 show(rollback?"回退到配置 #"+id:"编辑运行配置 · #"+base.ID,
  '<form id="settingsForm"><section id="settingInputs" '+(rollback?"hidden":"")+'>'+inputs+
  '<p class="hint">限速填 0 表示不限速，保留天数填 0 表示不按天清理。降低速度时请同时核对超时。</p></section>'+
  '<section id="settingReview" hidden></section><button type="button" id="settingBack" hidden>返回修改</button>'+
  '<button class="primary" type="submit">检查变更</button></form>');
 const form=$("#settingsForm"),review=$("#settingReview"),fields=$("#settingInputs");
 const submit=form.querySelector('[type="submit"]'),back=$("#settingBack");
 let pending;
 back.onclick=()=>{
  pending=null;review.replaceChildren();review.hidden=back.hidden=true;fields.hidden=false;
  submit.textContent="检查变更";$("#dialogError").textContent="";
 };
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  submit.disabled=back.disabled=true;
  $("#dialogError").textContent="";
  try{
   if(!pending){
    const payload={Base:base.ID};
    if(rollback)payload.Origin=Number(id);
    else payload.Values=Object.fromEntries([...new FormData(form)].map(([k,v])=>[k,Number(v)]));
    const resp=await api("settings/preview","POST",payload);
    if(!form.isConnected||!dialog.open)return;
    const values=resp.version.Values;
    const diff=settingFields.filter(([k])=>values[k]!==base.Values[k]).map(([k,label])=>[
     label,settingValue(k,base.Values[k]),settingValue(k,values[k])]);
    review.innerHTML=table("检查通过",["项目","当前","新配置"],diff)+
     (values.EventDays?'<p class="alert">当前约有 '+esc(resp.eligible)+' 条事件符合清理条件。保存一小时后开始分批清理，已删除的事件无法通过回退恢复。</p>':"")+
     '<label>管理员当前密码<input name="Current" type="password" autocomplete="current-password" required></label>';
    fields.hidden=true;review.hidden=false;back.hidden=rollback;pending=payload;
    submit.textContent=rollback?"确认回退":"确认保存";
    return;
   }
   const result=await api("settings/apply","POST",{...pending,Current:form.elements.namedItem("Current").value});
   if(form.isConnected)dialog.close();
   await refresh();toast("配置 #"+result.version.ID+" 已生效");
  }catch(err){
   if(form.isConnected){
    $("#dialogError").textContent=err.message;
    if(pending)form.elements.namedItem("Current").value="";
   }
  }finally{submit.disabled=back.disabled=false}
 };
 if(rollback)form.requestSubmit();
}
