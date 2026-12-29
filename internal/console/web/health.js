"use strict";

const riskAreas={backup:"主备份",replica:"副本",storage:"存储容量",drill:"恢复演练",diagnostic:"系统巡检",delivery:"通知投递"};
const riskLevels={critical:"优先处理",warning:"需关注",review:"待核查"};
let riskFilter="",riskLevel="",riskPage=0;

function riskAction(r){
 if(r.area==="diagnostic")return button("page","查看巡检","diagnostics");
 if(r.area==="delivery")return button("risk-delivery","查看失败通知");
 if(r.area==="storage"&&!r.location)return button("page","查看容量","pool");
 if(r.area==="drill")return button("risk-drill","查看演练",r.job);
 if(r.area==="replica"||r.area==="storage")return button("risk-copy","查看副本",r.location?r.job+":"+r.location:r.job);
 if(!data.jobs.some(j=>j.id===r.job))return data.me.Role==="admin"?button("page","查看告警","notices"):"联系管理员";
 return button("risk-job","查看任务",r.job);
}

function healthPanel(full){
 const h=data.health;
 if(!h)return '<p class="hint" role="status">正在读取健康数据…</p>';
 const risks=h.Risks;
 const groups=Object.entries(riskAreas).filter(([id])=>!["delivery","diagnostic"].includes(id)||data.me.Role==="admin");
 const tiles=groups.map(([id,label])=>{
  const rows=risks.filter(r=>r.area===id);
  const cls=rows[0]?.level||"clear";
  let text="未发现异常";
  if(id==="backup"&&!data.jobs.some(j=>j.archived!=="1"))text="暂无在用任务";
  if(id==="replica"&&!data.replicas?.length)text="尚未配置副本";
  if(id==="drill"&&!data.jobs.some(j=>j.latest)&&!data.replicas?.some(r=>r.drillable==="1"))text="暂无可演练版本";
  if(id==="delivery"&&!Object.keys(data.channels||{}).length)text="仅站内告警";
  return `<button data-do="risk-area" data-id="${id}" class="${cls}" aria-pressed="${full&&riskFilter===id}"><span>${label}</span><strong>${rows.length}</strong><small>${rows.length?riskLevels[cls]:text}</small></button>`;
 }).join("");
 const pending=h.Unacked==null?"":button("page","待确认告警 · "+h.Unacked,"notices");
 const header=`<article class="panel health"><div class="title"><h2>${full?"按类别查看":"当前风险"} · ${risks.length} 项</h2><div>${pending} ${button("risk-area",full?"清除筛选":"全部风险 →","")}</div></div>
 <div class="riskTiles">${tiles}</div></article>`;
 const relevant=risks.filter(r=>!full||!riskFilter||riskFilter===r.area);
 const filtered=relevant.filter(r=>!full||!riskLevel||riskLevel===r.level);
 const filters=full?'<div class="job-filters" role="group" aria-label="按风险级别筛选">'+[["","全部"],...Object.entries(riskLevels)].map(([id,title])=>
  `<button data-do="risk-level" data-id="${id}" aria-pressed="${id===riskLevel}">${title} · ${relevant.filter(r=>!id||r.level===id).length}</button>`).join("")+'</div>':"";
 const limit=full?20:4;
 const last=Math.max(0,Math.ceil(filtered.length/limit)-1);
 const current=full?Math.min(riskPage,last):0;
 if(full)riskPage=current;
 if(!full&&!risks.length)return header;
 const rows=filtered.slice(current*limit,(current+1)*limit).map(r=>[
  '<span class="tag risk-'+esc(r.level)+'">'+esc(riskLevels[r.level])+"</span>",
  esc(r.name)+"<small>"+esc(riskAreas[r.area])+(r.location?" · "+(r.area==="diagnostic"?noticeKind(r.location):esc(r.location)):"")+"</small>",
  esc(r.message),riskAction(r)
 ]);
 const pager=full&&last?'<div class="pager">'+(current?button("risk-prev","上一页"):"")+"<span>第 "+(current+1)+" / "+(last+1)+" 页</span>"+(current<last?button("risk-next","下一页"):"")+"</div>":"";
 return header+filters+table(full?(riskAreas[riskFilter]||"全部风险")+" · "+filtered.length+" 项":"优先查看 · "+rows.length+" 项",
  ["级别","任务 / 位置","原因","处理入口"],rows,"当前筛选条件下没有风险项")+pager+
  (full?'<p class="hint">同一类别中按任务和位置合并原因。确认告警仅登记经办人，恢复后对应风险才会解除。</p>':"");
}

async function riskCommand(op,id){
 if(op==="risk-level"){riskLevel=id;riskPage=0;render();return}
 if(op==="risk-prev"||op==="risk-next"){riskPage=Math.max(0,riskPage+(op==="risk-prev"?-1:1));render();return}
 if(op==="risk-area"){
  riskFilter=id;riskLevel="";riskPage=0;focusList="";page="risks";
  render();await refresh();return;
 }
 if(op==="risk-delivery"){page="notices";focusList="";resetNoticeHistory("failed");await refreshHistory();return}
 if(op==="risk-copy")resetCopyHistory();
 focusList="one:"+id;
 page={"risk-job":"jobs","risk-copy":"copies","risk-drill":"drills"}[op];
 render();await refresh();
}
