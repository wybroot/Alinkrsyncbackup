"use strict";
const reviewKinds={content:"内容变化",size:"长度变化",missing:"缺失",extra:"额外条目",type:"类型变化",link:"链接变化",mode:"权限变化",owner:"属主或属组变化",mtime:"修改时间变化"};

function reviewHistoryHTML(r,reviews,canReview){
 if(!["succeeded","partial"].includes(r.state))return "";
 const rows=reviews.map(x=>[when(x.created),badge(x.state),progress(x),button("archive-review-show","查看复查报告",x.id)]);
 const pending=reviews.some(active);
 return "<h3>恢复后复查</h3>"+
  (canReview?button("archive-review-start","复查恢复目录",r.id):pending?"":'<p class="hint">请核对原副本、目标授权和恢复范围是否仍可用。</p>')+
  '<p class="hint">按签名清单重新读取本地隔离目录。保留现有文件，不修改副本状态。</p>'+
  (rows.length?table("最近 20 次复查",["提交时间","状态","阶段","报告"],rows):"");
}

function reviewHTML({Run:r,Result:x},filter="all"){
 let body="";
 if(x){
  const rows=[];
  x.Issues.forEach((item,i)=>{
   if(filter!=="all"&&!item.Kinds.includes(filter))return;
   rows.push([esc(item.Path),item.Kinds.map(k=>esc(reviewKinds[k]||k)).join("、"),
    item.Recoverable?'<label><input type="checkbox" class="review-file" value="'+i+'"> 选择</label>':"仅核对"]);
  });
  body=table("复查结果",["一致 / 预期条目","差异条目（含额外）","跳过链接","内容校验通过"],[
   [esc(x.Matched)+" / "+esc(x.Expected),esc(x.Differences),esc(x.Skipped),esc(x.VerifiedFiles)+" 个文件 · "+size(x.VerifiedBytes)]
  ]);
  if(x.Differences){
   body+='<div class="pager">'+button("archive-review-filter","全部","all",filter==="all"?"primary":"")+
    Object.entries(x.Counts).map(([k,n])=>button("archive-review-filter",esc(reviewKinds[k]||k)+" · "+esc(n),k,filter===k?"primary":"")).join("")+"</div>"+
    table("差异明细",["相对路径","差异","重新恢复"],rows,"当前明细中没有该类条目")+
    '<p class="hint">最多保存 100 条差异明细，分类计数覆盖全部。同一条目可有多种差异。切换分类会清空选择。</p>'+
    (x.Issues.some(i=>i.Recoverable) ? button("archive-review-repair","预览重新恢复",r.id,"primary") : "");
  }
 }
 return '<section id="archiveRestore"><h3>隔离目录复查</h3><p>'+esc(r.pool)+" · "+esc(r.origin)+" → "+esc(r.destination)+" / archive-"+esc(r.run)+"</p>"+
  "<p>"+when(r.created)+" · "+badge(r.state)+" "+progress(r)+"</p>"+body+
  '<div class="pager">'+button("archive-report","返回恢复详情",r.run)+
  (["running","queued"].includes(r.state)?button("archive-review-cancel","取消复查",r.id):"")+
  (!active(r)?button("archive-review-export","导出复查 JSON"):"")+"</div></section>";
}
