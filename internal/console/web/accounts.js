"use strict";

const accountLabels={create:"新增账号",password:"修改本人密码",access:"调整权限",disable:"停用账号",enable:"启用账号",reset:"重置密码"};

function scopeLabel(d,value,role){
 if(value==="*")return "全部来源";
 const [kind,id,pool]=String(value||"").split(":");
 if(!id)return value||"—";
 const job=d.jobs?.find(j=>j.id===id)?.name||id;
 if(kind==="job")return job+(role==="operator"?" · 单个任务":" · 全部主池和副本");
 if(kind==="primary")return job+" · "+(pool==="default"?"默认主池":"主池 "+pool);
 const target=d.replicas?.find(r=>r.id===pool)?.target||d.scopeReplica?.[0]?.target||pool;
 return job+" · 副本 "+target;
}

function resourceOptions(d,role){
 if(!["restorer","operator"].includes(role))return "";
 const options=[];
 for(const j of d.jobs||[]){
  const values=["job:"+j.id];
  if(role==="restorer")values.push(...["default",...(d.primaries||[])].map(p=>"primary:"+j.id+":"+p),
   ...(d.replicas||[]).filter(r=>r.job===j.id).map(r=>"replica:"+j.id+":"+r.id));
  options.push('<optgroup label="'+esc(j.name+" · "+j.host)+'">'+values.map(v=>'<option value="'+esc(v)+'">'+esc(scopeLabel(d,v,role))+'</option>').join("")+'</optgroup>');
 }
 return options.join("");
}

function accountPage(d){
 const scope=(value,role)=>esc(scopeLabel(d,value,role));
 const summary=table("我的账号",["账号","角色","授权范围","操作"],[[
  esc(d.me.Name),roles[d.me.Role],scope(d.me.Scope,d.me.Role),button("account-password","修改密码",d.me.Name)
 ]]);
 const extra=name=>(d.accountGrants||[]).filter(g=>g.name===name).map(g=>"<small>附加 · "+esc(roles[g.role])+" · "+scope(g.scope,g.role)+"</small>").join("");
 const users=d.me.Role==="admin"?table("账号管理",["账号","角色","授权范围","操作"],d.accounts.map(u=>[
  esc(u.name),u.role==="disabled"?"已停用":roles[u.role]+extra(u.name),scope(u.scope,u.role),
  u.name===d.me.Name?"当前账号":u.role==="disabled"?button("account-enable","重新启用",u.name):
   button("account-access","调整权限",u.name)+button("account-reset","重置密码",u.name)+button("account-disable","停用",u.name)
 ])):"";
 return summary+users+table("有效会话",["账号 / 会话标识","登录时间","到期时间","操作"],d.sessions.map(s=>[
  esc(s.Name)+"<small>"+esc(roles[s.Role]||"")+" · "+esc(s.Ref.slice(0,8))+"</small>",when(s.Started),when(s.Expires),
  s.Current?"当前会话":button("account-revoke","结束会话",s.Ref)
 ]))+'<p class="hint">会话最长有效 8 小时。结束会话后，下一次请求需要重新登录。已提交的备份和恢复会继续执行。</p>';
}

function accountFailure(error,self){
 if(error.status>=400&&error.status<500&&error.status!==408)return "";
 return "未能确认操作结果。"+(self?"请重新登录核对密码是否已修改。":"请关闭窗口，刷新后核对账号和审计记录，避免重复提交。");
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
 const extra=(data.accountGrants||[]).filter(g=>op==="access"&&g.name===id);
 const resources={operator:resourceOptions(data,"operator"),restorer:resourceOptions(data,"restorer")};
 const grants=Object.keys(roles).map(r=>{
  const options=["admin","auditor"].includes(r)?"":sources+resources[r];
  return `<label data-grant="${r}">${esc(roles[r])}<select name="Grant_${r}"><option value="">不授权</option>${options}<option value="*">全部来源（含未来新增）</option></select></label>`;
 }).join("");
 const access='<label>默认角色<select name="Role">'+roleOptions+'</select></label>'+
  '<label>授权范围<select name="Scope" required><option value="">请选择来源</option>'+sources+'<option value="*">全部来源（含未来新增）</option></select></label>'+
  '<p id="permissionHint" class="hint"></p><fieldset><legend>附加角色及授权范围</legend>'+grants+'<p class="hint">每次登录仅启用一个角色。选择全部来源会包括将来登记的来源。</p></fieldset>';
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
  for(const g of extra){
   const choice=fields.namedItem("Grant_"+g.role);
   if(!Array.from(choice.options).some(o=>o.value===g.scope))choice.add(new Option("已失效 · "+g.scope,g.scope));
   choice.value=g.scope;
  }
  const update=()=>{
   for(const r of Object.keys(roles)){
    const grant=fields.namedItem("Grant_"+r);
    grant.disabled=r===role.value;
    grant.closest("label").hidden=grant.disabled;
   }
   const global=["admin","auditor"].includes(role.value);
   scope.innerHTML='<option value="">请选择范围</option>'+sources+(resources[role.value]||"")+'<option value="*">全部来源（含未来新增）</option>';
   scope.disabled=global;scope.value=global?"*":"";
   $("#permissionHint").textContent={
    admin:"可管理全部来源、任务和账号。恢复目标仍需单独授权。",
    auditor:"可查看全部来源的运行记录和审计，不能触发备份或恢复。",
    operator:"可选来源或单个任务。单任务运维不能新建任务或触发未授权的前置任务。运维角色不能下载备份内容。",
    restorer:"可选来源、单个任务、任务所在主池或一条复制任务。任务授权包括未来新增的池。恢复目标还需单独授权。"
   }[role.value];
  };
  if(op==="access")role.value=target.role;
  role.onchange=update;update();
  if(op==="access"&&!scope.disabled)scope.value=target.scope;
 }
 form.onsubmit=async e=>{
  e.preventDefault();
  const submit=form.querySelector("button");
  if(submit.disabled)return;
  const body=Object.fromEntries(new FormData(form));
  if(!create)body.Name=id;
  if(!self&&!create)body.Revision=target.revision;
  if(choose){
   body.Scope=fields.namedItem("Scope").value;
   body.Additional=[];
   for(const r of Object.keys(roles)){
    const name="Grant_"+r;
    if(body[name]&&r!==body.Role)body.Additional.push({Role:r,Scope:body[name]});
    delete body[name];
   }
  }
  if(password&&body.Password!==body.Repeat){$("#dialogError").textContent="两次新密码不一致";return}
  delete body.Repeat;
  const session=data.me.CSRF;
  submit.disabled=true;
  let uncertain=false;
  try{
   await api("accounts/"+op,"POST",body);
   if(data?.me.CSRF!==session)return;
   if(self){signedOut();toast("密码已修改，请重新登录");return}
   if(form.isConnected)dialog.close();
   await refresh();toast(accountLabels[op]+"成功");
  }catch(err){
   if(data?.me.CSRF!==session)return;
   const warning=accountFailure(err,self);
   uncertain=Boolean(warning);
   if(form.isConnected&&dialog.open){
    fields.namedItem("Current").value="";
    if(uncertain){
     for(const input of form.querySelectorAll("input,select")){if(input.type==="password")input.value="";input.disabled=true}
     submit.textContent="操作结果待核对";
    }
    $("#dialogError").textContent=warning||err.message;
   }else if(uncertain)toast(warning);
   if(uncertain)await refresh();
  }finally{submit.disabled=uncertain}
 };
}
