"use strict";

let diagnosticFilter="";
const diagnosticStates={failed:"异常",warning:"需关注",unknown:"未确认",ok:"通过"};
const diagnosticGroups={system:"系统",capacity:"容量",source:"来源",target:"目标池"};

function diagnosticsPage(d){
 const report=d.diagnostics;
 if(!report)return '<p role="status">正在读取巡检结果…</p>';
 const p=report.Progress,admin=d.me.Role==="admin",all=report.Checks;
 const actions=(admin&&!p?.Running?button("diagnose","本机巡检","local")+button("diagnose","巡检并检查连接","connections","primary"):"")+button("diagnostic-export","导出 JSON");
 const mode={auto:"定时本机巡检",local:"手动本机巡检",connections:"本机与连接巡检"}[p?.Mode];
 const progress=p?.Started?'<div class="diagnosticProgress" role="status">'+esc(mode)+" · "+
  (p.Running?"执行中":"已结束")+" · 已检查 "+esc(p.Done)+" / "+esc(p.Total)+
  (p.Running?'<progress aria-label="巡检进度" '+(p.Total?'max="'+esc(p.Total)+'" value="'+esc(p.Done)+'"':"")+'></progress>':"")+
  "<small>开始 "+when(p.Started)+(p.Ended?" · 结束 "+when(p.Ended):"")+"</small>"+
  (p.Error?'<p class="bad">'+esc(p.Error)+"</p>":"")+"</div>":"";
 const top='<article class="panel health"><div class="title"><h2>巡检结果</h2><div>'+actions+'</div></div>'+
  progress+'<div class="riskTiles">'+Object.entries(diagnosticStates).map(([id,label])=>
  `<button data-do="diagnostic-filter" data-id="${id}" aria-pressed="${diagnosticFilter===id}" class="${{failed:"critical",warning:"warning",unknown:"review",ok:"clear"}[id]}"><span>${label}</span><strong>${all.filter(r=>r.state===id).length}</strong></button>`).join("")+'</div></article>';
 const checks=Object.keys(diagnosticStates).flatMap(k=>all.filter(r=>r.state===k&&(!diagnosticFilter||diagnosticFilter===k)));
 const rows=checks.map(r=>[
  esc(r.name)+"<small>"+esc(diagnosticGroups[r.group])+"</small>",
  `<span class="tag ${{failed:"failed",ok:"succeeded",warning:"risk-warning",unknown:""}[r.state]}">${diagnosticStates[r.state]}</span>`,
  esc(r.message),when(r.checked),esc(r.advice||"—"),
  r.group==="capacity"||r.group==="target"?button("page","存储池","pool"):r.group==="source"?button("page","来源主机","hosts"):button("page","运维中心","operations")
 ]);
 return top+'<p class="hint">服务启动时和每小时自动检查本机。来源与目标池采用最近一次检查结果，超过 15 分钟建议复查。目标池只核对标识，写入能力请在「存储池」单独测试。</p>'+
  (diagnosticFilter?button("diagnostic-filter","显示全部",""):"")+
  table((diagnosticStates[diagnosticFilter]||"全部检查")+" · "+rows.length+" 项",["检查项","状态","结果","检查时间","处理建议","查看"],rows,"当前筛选条件下没有检查项");
}

async function diagnosticCommand(op,id){
 if(op==="diagnostic-filter"){diagnosticFilter=diagnosticFilter===id?"":id;render();return}
 if(op==="diagnostic-export"){
  const a=document.createElement("a");
  const report={exported:new Date().toISOString(),...data.diagnostics};
  a.href=URL.createObjectURL(new Blob([JSON.stringify(report,null,2)],{type:"application/json"}));
  a.download="system-diagnostics.json";a.click();
  setTimeout(()=>URL.revokeObjectURL(a.href),1000);return;
 }
 if(id==="connections"&&!confirm("将依次检查所有已登记来源和目标池，包括连接业务服务器及读取目标池标识。确认开始？"))return;
 await api("diagnostics/"+id,"POST",{});
 diagnosticFilter="";
 await refresh();
 toast("已提交巡检，请查看进度和各项结果");
}
