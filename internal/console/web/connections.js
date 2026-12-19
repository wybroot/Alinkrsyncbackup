"use strict";

const connectionKinds={
 local:"Linux 本地目录",export:"离线导出目录",ssh:"Linux SSH",
 windows:"Windows 静态批次",smb:"Windows 只读 SMB",
 mysql:"MySQL",postgresql:"PostgreSQL",
 "local-target":"本地副本",nas:"NAS",sftp:"SFTP",s3:"S3 兼容存储"
};
const isPoolKind=kind=>["local-target","nas","sftp","s3"].includes(kind);

function connectionsPage(){
 const aliases=Object.keys(data.profiles).sort();
 if(!aliases.length)return table("连接模板",[],[],"尚未启用连接模板。请在服务器配置 profiles.json 并通过 -profiles 加载。");
 const choices=aliases.map(id=>{
  const kind=data.profiles[id],pool=isPoolKind(kind);
  return [esc(id),esc(connectionKinds[kind]),button("connection",pool?"新增副本目标":"新增来源",id)];
 });
 const saved=Object.values(data.connections||{}).map(x=>{
  const kind=data.profiles[x.Profile],pool=isPoolKind(kind);
  return [esc(x.Name),esc(x.ID),esc(x.Profile)+" · "+esc(connectionKinds[kind]),
   esc([x.Windows,x.Database,x.Path].filter(Boolean).join(" / ")||"模板默认值"),
   pool?button("page","管理存储池","pool"):button("page","备份任务","jobs")];
 });
 return '<p class="hint">选择服务器已授权的连接模板。凭据保存在服务器上。保存来源后可创建任务，副本目标还需到存储池登记。</p>'+
 table("连接模板",["模板","类型","操作"],choices)+
 table("通过此页面新增的连接",["名称","标识","模板与类型","业务参数","下一步"],saved);
}

function connectionFields(kind){
 if(["mysql","postgresql"].includes(kind)){
  return '<label>数据库名<input name="Database" required></label>'+
   '<label>导出预留空间（MiB）<input type="number" name="ReserveMiB" min="64" max="1099511627776" required value="1024"></label>'+
   (kind==="mysql"?'<label><input type="checkbox" required name="DDLPaused"> 我已安排在导出期间暂停 DDL</label>':"");
 }
 const computer=["windows","smb"].includes(kind)?'<label>Windows 计算机名<input name="Windows" required></label>':"";
 const folder=["smb","ssh"].includes(kind)?"":'<label>相对'+(kind==="s3"?"前缀":"子目录")+'（可留空使用模板根）<input name="Path" placeholder="例如 finance/2026"></label>';
 return computer+folder;
}

function connectionEditor(alias){
 const kind=data.profiles[alias],pool=isPoolKind(kind);
 show(pool?"新增副本目标":"新增来源",`<form id="connectionForm">
  <p>${esc(alias)} · ${esc(connectionKinds[kind])}</p>
  <label>唯一标识<input required name="ID" maxlength="64" pattern="[A-Za-z0-9][A-Za-z0-9._\\-]*" placeholder="例如 office-01"></label>
  <label>显示名称<input required name="Name" maxlength="40"></label>
  ${connectionFields(kind)}
  <p class="hint">${pool?"请准备专用空目录或前缀。测试会写入、读回并删除临时对象。":"测试通过后可登记为来源主机。"}保存后连接标识和模板固定。</p>
  <p role="status" id="connectionStatus"></p>
  <button class="primary" type="submit">测试连接</button></form>`);
 const form=$("#connectionForm"),status=$("#connectionStatus"),submit=form.querySelector("button");
 let confirmed="";
 form.oninput=()=>{
  confirmed="";status.textContent="";$("#dialogError").textContent="";
  submit.textContent="测试连接";
 };
 form.onsubmit=async e=>{
  e.preventDefault();
  if(submit.disabled)return;
  const payload={Profile:alias,...Object.fromEntries(new FormData(form))};
  if(payload.ReserveMiB)payload.ReserveMiB=Number(payload.ReserveMiB);
  if(payload.DDLPaused)payload.DDLPaused=true;
  const body=JSON.stringify(payload),save=body===confirmed;
  submit.disabled=true;
  for(const input of form.querySelectorAll("input"))input.disabled=true;
  $("#dialogError").textContent="";
  status.innerHTML=(save?"重新测试并保存中":"正在测试连接")+'<progress aria-label="连接测试"></progress>';
  try{
   const report=await api("connections/"+(save?"save":"preview"),"POST",payload);
   if(!form.isConnected||!dialog.open)return;
   if(save){
    dialog.close();page=pool?"pool":"jobs";await refresh();
    toast(pool?"目标已保存，请登记存储池":"已登记来源，可创建备份任务");return;
   }
   confirmed=body;status.textContent=report.message;
   submit.textContent=pool?"确认保存目标":"确认登记来源";
  }catch(err){
   if(form.isConnected&&dialog.open){form.oninput();$("#dialogError").textContent=err.message}
  }finally{
   submit.disabled=false;
   for(const input of form.querySelectorAll("input"))input.disabled=false;
  }
 };
}
