"use strict";

const accountLabels={create:"新增账号",password:"修改本人密码",access:"调整权限",disable:"停用账号",enable:"启用账号",reset:"重置密码"};

function accountPage(d){
 const scope=value=>value==="*"?"全部来源":esc(value||"—");
 const summary=table("我的账号",["账号","角色","来源范围","操作"],[[
  esc(d.me.Name),roles[d.me.Role],scope(d.me.Scope),button("account-password","修改密码",d.me.Name)
 ]]);
 const users=d.me.Role==="admin"?table("账号管理",["账号","角色","来源范围","操作"],d.accounts.map(u=>[
  esc(u.name),u.role==="disabled"?"已停用":roles[u.role],scope(u.scope),
  u.name===d.me.Name?"当前账号":u.role==="disabled"?button("account-enable","重新启用",u.name):
   button("account-access","调整权限",u.name)+button("account-reset","重置密码",u.name)+button("account-disable","停用",u.name)
 ])):"";
 return summary+users+table("有效会话",["账号 / 会话标识","登录时间","到期时间","操作"],d.sessions.map(s=>[
  esc(s.Name)+"<small>"+esc(s.Ref.slice(0,8))+"</small>",when(s.Started),when(s.Expires),
  s.Current?"当前会话":button("account-revoke","结束会话",s.Ref)
 ]))+'<p class="hint">会话最长有效 8 小时。结束会话后，下一次请求需要重新登录。已提交的备份和恢复会继续执行。</p>';
}

async function accountCommand(op,id){
 if(op==="revoke"){
  const s=data.sessions.find(s=>s.Ref===id);
  if(!s||s.Current)return toast("会话已变化，请刷新");
  if(!confirm("确认结束 "+s.Name+" 于 "+when(s.Started)+" 登录的会话？"))return;
  await api("accounts/revoke","POST",{Name:s.Name,Ref:id});
  await refresh();toast("会话已结束");return;
 }
 const self=op==="password",create=op==="create";
 const target=data.accounts?.find(u=>u.name===id);
 if(!self&&!create&&!target)return toast("账号已变更，请刷新");
 const choose=["create","enable","access"].includes(op);
 const password=["create","enable","reset","password"].includes(op);
 const roleOptions=["operator","restorer","auditor","admin"].map(r=>'<option value="'+r+'">'+roles[r]+'</option>').join("");
 const sources=(data.hosts||[]).filter(h=>h.probe!=="来源配置变更").map(h=>'<option value="'+esc(h.id)+'">'+esc(h.name)+" · "+esc(h.id)+'</option>').join("");
 const input=(name,title,autocomplete)=>'<label>'+title+'<input type="password" required name="'+name+'" autocomplete="'+autocomplete+'"></label>';
 const access='<label>角色<select name="Role">'+roleOptions+'</select></label>'+
  '<label>来源范围<select name="Scope" required><option value="">请选择来源</option>'+sources+'<option value="*">全部来源（含未来新增）</option></select></label>'+
  '<p id="permissionHint" class="hint"></p>';
 const warning=op==="disable"?"停用将清除登录密码并结束全部会话。重新启用时需要重新授权并设置新密码。":
  create?"请核对账号名和授权范围。":op==="enable"?"请核对该账号原有的恢复目标授权。":"保存后该账号的全部会话将失效，需要重新登录。";
 show(accountLabels[op]+(create?"":" · "+id),'<form id="accountForm">'+
  (create?'<label>账号名<input name="Name" required maxlength="64" autocomplete="off" placeholder="字母或数字开头，可包含点、下划线和短横线"></label>':"")+
  (choose?access:"")+input("Current","你的当前密码 · "+esc(data.me.Name),"current-password")+
  (password?input("Password","新密码（12 至 256 字节）","new-password")+input("Repeat","再次输入新密码","new-password"):"")+
  '<p class="hint">'+warning+'</p><button class="primary">确认'+accountLabels[op]+'</button></form>');
 const form=$("#accountForm"),fields=form.elements;
 if(choose){
  const role=fields.namedItem("Role"),scope=fields.namedItem("Scope");
  const update=()=>{
   const global=["admin","auditor"].includes(role.value);
   scope.disabled=global;scope.value=global?"*":"";
   $("#permissionHint").textContent={
    admin:"可管理全部来源、任务和账号。恢复目标仍需单独授权。",
    auditor:"可查看全部来源的运行记录和审计，不能触发备份或恢复。",
    operator:"可管理授权来源的备份计划和运行任务，不能下载备份内容。",
    restorer:"可浏览和下载授权来源的备份文件。写入恢复目标还需单独授权。"
   }[role.value];
  };
  if(op==="access")role.value=target.role;
  role.onchange=update;update();
  if(op==="access"&&!scope.disabled)scope.value=target.scope;
 }
 form.onsubmit=async e=>{
  e.preventDefault();
  const body=Object.fromEntries(new FormData(form));
  if(!create)body.Name=id;
  if(!self&&!create)body.Revision=target.revision;
  if(choose)body.Scope=fields.namedItem("Scope").value;
  if(password&&body.Password!==body.Repeat){$("#dialogError").textContent="两次新密码不一致";return}
  delete body.Repeat;
  const submit=form.querySelector("button");
  submit.disabled=true;
  try{
   await api("accounts/"+op,"POST",body);
   if(self){signedOut();toast("密码已修改，请重新登录");return}
   if(form.isConnected)dialog.close();
   await refresh();toast(accountLabels[op]+"成功");
  }catch(err){
   if(form.isConnected){fields.namedItem("Current").value="";$("#dialogError").textContent=err.message}
  }finally{submit.disabled=false}
 };
}
