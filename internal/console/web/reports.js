"use strict";

let reportQuery="";
const reportRate=(n,total)=>total?(100*n/total).toFixed(1)+"%":"—";
function drillSummary(d){
 const total=d.Success+d.Failed+d.Partial+d.Interrupted;
 return total?d.Success+" / "+total+"<small>部分 "+d.Partial+" · 失败 "+d.Failed+" · 中断 "+d.Interrupted+"</small>":"—";
}
function reportTable(title,first,rows){
 return table(title,[first,"成功 / 失败","成功率","取消 / 中断","已知逻辑大小","副本覆盖","主池演练通过 / 总数","副本演练通过 / 总数"],
  rows.map(r=>[esc(r.Label),r.Success+" / "+r.Failed,reportRate(r.Success,r.Success+r.Failed),r.Canceled+" / "+r.Interrupted,
   size(r.Bytes)+(r.UnknownSize?"<small>另有 "+r.UnknownSize+" 份未知</small>":""),
   reportRate(r.Covered,r.Success)+"<small>"+r.Covered+" / "+r.Success+"</small>",drillSummary(r.Primary),drillSummary(r.Replica)]));
}
function reportChart(rows){
 const max=Math.max(1,...rows.map(d=>d.Bytes));
 const step=960/rows.length;
 const bars=rows.map((d,i)=>{
  const h=d.Bytes?Math.max(1,120*d.Bytes/max):0;
  return `<rect x="${i*step}" y="${122-h}" width="${step*.83}" height="${h}" fill="#17786c"><title>${esc(d.Label)} · ${size(d.Bytes)} · ${d.Success} 份</title></rect>`;
 }).join("");
 return `<article class="panel report-chart"><h2>每日成功备份逻辑大小</h2>
 <p class="hint">每日峰值 ${size(Math.max(...rows.map(d=>d.Bytes)))} · 未计入大小未知的记录，硬链接共享内容会重复计入。</p>
 <svg viewBox="0 0 960 124" role="img" aria-label="每日备份逻辑大小趋势，具体数值见每日明细">${bars}</svg>
 <div>${esc(rows[0].Label)}<span>${esc(rows.at(-1).Label)}</span></div></article>`;
}
function forecastTable(main,additional){
 if(!main)return "";
 const rows=[["默认主池",main],...Object.entries(additional||{})].map(([name,f])=>{
  const rate=f.Samples>=20&&f.Last-f.First>=86400&&f.Status!=="无近期有效采样"&&f.Days!==0;
  const reason=f.ResetReason&&f.Samples?"<small>"+esc(f.ResetReason)+" · 从 "+when(f.First)+" 重新统计</small>":"";
  return [esc(name),f.Samples+" 次"+reason,when(f.Last),f.Total?size(f.Free):"—",rate?(f.DailyGrowth<0?"−":"")+size(Math.abs(f.DailyGrowth)):"—",
   (f.Days>0?"约 "+f.Days+" 天":"—")+"<small>"+esc(f.Status)+"</small>"];
 });
 return table("主池容量预测 · 最近 7 天采样",["主池","有效采样","最近采样","剩余空间","每日净增长","达到 95% 使用率"],rows)+
  '<p class="hint">按最近连续采样的磁盘用量线性估算，独立于报表日期。更换文件系统或容量变化后重新估算。同一磁盘上的主池共用空间，余量不能累加。</p>';
}
function reportsPage(d){
 const r=d.report,t=r.Total;
 const cards=[
  ["主备份成功率",reportRate(t.Success,t.Success+t.Failed),t.Success+" 成功 · "+t.Failed+" 失败"],
  ["已知逻辑大小",size(t.Bytes),t.UnknownSize+" 份大小未知"],
  ["当前副本覆盖率",reportRate(t.Covered,t.Success),t.Covered+" / "+t.Success+" 个成功版本"],
  ["恢复演练通过",t.Primary.Success+t.Replica.Success+" 次","主池 "+t.Primary.Success+" · 副本 "+t.Replica.Success]
 ];
 const opts=d.jobs.map(j=>'<option value="'+esc(j.id)+'" '+(j.id===r.Job?"selected":"")+'>'+esc(j.name)+'</option>').join("");
 return `<form id="reportForm" class="filters">
 <label>统计任务<select name="reportJob"><option value="">全部授权任务</option>${opts}</select></label>
 <label>开始日期<input type="date" name="reportStart" required value="${esc(r.Start)}"></label>
 <label>结束日期（含）<input type="date" name="reportEnd" required value="${esc(r.End)}"></label>
 <div><button class="primary">生成报表</button></div></form>
 <p class="hint">${esc(r.Start)} 至 ${esc(r.End)} · ${esc(r.Zone)} · ${esc(r.Job?r.Jobs[0]?.Label:"全部授权任务")} · 生成于 ${when(r.At)}</p>
 <div class="stats">${cards.map(([label,n,detail])=>'<article><small>'+label+'</small><strong>'+n+'</strong><small>'+detail+'</small></article>').join("")}</div>
 <p class="hint">按完成时间统计，成功率只计算成功和失败的执行。生成报表时，每个成功版本只要有一份副本符合演练选取条件，就计入一次覆盖。本机副本也计入。覆盖率按登记信息计算，实际恢复能力请通过演练确认。</p>`+
 reportChart(r.Daily)+forecastTable(r.Forecast,r.PrimaryForecasts)+reportTable("按任务统计","任务",r.Jobs)+
 reportTable("每日明细","日期",r.Daily.slice().reverse());
}

function reportCSV(r){
 const header=["开始","结束","时区","分组","名称","标识","成功","失败","取消","中断","成功率","已知逻辑字节","大小未知","有副本","覆盖率"];
 for(const label of ["主池","副本"])for(const result of ["通过","部分","失败","中断"])header.push(label+"演练"+result);
 const rows=[header];
 function add(kind,x){
  const row=[r.Start,r.End,r.Zone,kind,x.Label||"",x.ID||"",x.Success,x.Failed,x.Canceled,x.Interrupted,reportRate(x.Success,x.Success+x.Failed),x.Bytes,x.UnknownSize,x.Covered,reportRate(x.Covered,x.Success)];
  for(const d of [x.Primary,x.Replica])row.push(d.Success,d.Partial,d.Failed,d.Interrupted);
  rows.push(row);
 }
 add("合计",r.Total);
 for(const j of r.Jobs)add("任务",j);
 for(const day of r.Daily)add("日期",day);
 return csvDocument(rows);
}
function csvDocument(rows){
 const cell=value=>{
  let text=String(value);
  if(/^\s*[=+\-@]|^[\t\r\n]/.test(text))text="'"+text;
  return '"'+text.replaceAll('"','""')+'"';
 };
 return "\uFEFF"+rows.map(row=>row.map(cell).join(",")).join("\r\n")+"\r\n";
}
function downloadReport(format,r){
 const csv=format==="csv";
 const file=new Blob([csv?reportCSV(r):JSON.stringify(r,null,2)],{type:csv?"text/csv;charset=utf-8":"application/json"});
 const a=document.createElement("a");a.download="backup-"+r.Start+"-"+r.End+"."+format;
 a.href=URL.createObjectURL(file);a.click();setTimeout(()=>URL.revokeObjectURL(a.href),60000);
}

function bindReportForm(){
 const form=$("#reportForm");
 form.oninput=()=>{
  for(const type of ["csv","json"])$('[data-do="report-'+type+'"]').disabled=true;
  $("#sync").textContent="筛选条件已修改，请重新生成报表后导出";
 };
 form.onsubmit=async e=>{
  e.preventDefault();
  const fields=new URLSearchParams(new FormData(form));
  const from=Date.parse(fields.get("reportStart")),to=Date.parse(fields.get("reportEnd"));
  if(!(to>=from&&to-from<=365*86400000)){toast("请检查日期，最多选择 366 天");return}
  const today=new Date(Date.now()+8*3600000).toISOString().slice(0,10);
  if(fields.get("reportEnd")>today){toast("截止日期不能晚于今天");return}
  reportQuery=fields.toString();
  await refresh();
 };
}
