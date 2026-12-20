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

const maxReviewFiles=1000;

function addReviewFiles(chosen,files){
 const merged=new Map(chosen);
 for(const item of files)merged.set(item.Index,item.Path);
 if(merged.size>maxReviewFiles)throw Error("合并后超过 1000 个普通文件，请缩小筛选范围或清空选择");
 return merged;
}

function reviewCoverageHTML(c,pending,id,limit){
 if(!c)return "";
 return table("当前筛选范围的恢复进度",["可恢复文件","恢复成功","已发布有提示","排队或执行中","待恢复"],[
  [c.Total,c.Completed,c.Partial,c.Active,c.Pending].map(esc)
 ])+'<div class="pager">'+button("archive-review-pending",pending?"显示全部差异":"仅看待恢复文件")+
 button("archive-review-show","刷新进度",id)+
 (c.Pending?'<label>每批文件数<input type="number" min="1" max="1000" id="reviewLimit" value="'+esc(limit)+'"></label>'+
 button("archive-review-batch","预览下一批",id,"primary"):"")+
 '</div><p class="hint">进度按本报告关联的恢复和重试记录去重。下一批按当前筛选自动选择待恢复文件，与手动勾选分开。每批写入独立目录。</p>';
}

function reviewRepairsHTML(repairs){
 if(!repairs?.length)return "";
 return table("关联的最近 20 次恢复和重试",["提交时间","来源池 / 隔离目标","状态和进度","结果"],repairs.map(r=>[
  when(r.created),esc(r.pool)+" → "+esc(r.destination)+"<small>"+(["succeeded","partial"].includes(r.state)?"archive-":"任务 ")+esc(r.id)+"</small>",
  badge(r.state)+" "+progress(r),button("archive-report","查看恢复结果",r.id)
 ]));
}

function reviewChoices(chosen){
 return '<span aria-live="polite">已选 '+chosen.size+' / '+maxReviewFiles+'</span>'+
  (chosen.size?button("archive-review-clear","清空选择")+'<details><summary>核对已选路径</summary><ol class="selected-paths">'+
   Array.from(chosen,([index,path])=>"<li>"+esc(path)+button("archive-review-remove","移除",index)+"</li>").join("")+"</ol></details>":"");
}

function toggleReviewFile(chosen,item,checked){
 if(!item?.Recoverable)return false;
 if(!checked)chosen.delete(item.Index);
 else if(chosen.size>=maxReviewFiles&&!chosen.has(item.Index))return false;
 else chosen.set(item.Index,item.Path);
 return true;
}

document.addEventListener("change",e=>{
 if(!e.target.matches?.("#archiveRestore .review-file"))return;
 const v=archiveView;
 if(!v?.review?.Result)return;
 const item=v.review.Result.Issues.find(x=>x.Index===Number(e.target.value));
 if(!toggleReviewFile(v.reviewPage.chosen,item,e.target.checked)){
  e.target.checked=false;
  $("#dialogError").textContent="每次最多选择 1000 个普通文件";
  return;
 }
 $("#dialogError").textContent="";
 $("#reviewChoices").innerHTML=reviewChoices(v.reviewPage.chosen);
});

function repairFileHTML({Review,Path,Items,Next,Published},pages){
 const rows=Items.map(r=>{
  const check={matched:"该文件一致",different:"该文件有差异",unchecked:"未复查",unknown:"结果未确认"}[r.check]||"结果未确认";
  const kinds=(r.kinds||"").split(",").map(k=>esc(reviewKinds[k]||k)).join("、");
  return [when(r.created)+"<small>"+esc(r.id)+(r.retryOf?" · 重试自 "+esc(r.retryOf):"")+"</small>",
   esc(r.pool)+" → "+esc(r.destination)+"<small>"+(r.relative?esc(r.relative):"未发布")+"</small>",
   badge(r.state)+" "+progress(r),
   check+(kinds?" · "+kinds:"")+(r.review?"<small>整批 "+badge(r.reviewState)+" "+when(r.reviewed)+"</small>":""),
   button("archive-report","查看恢复结果",r.id)+(r.review?button("archive-review-show","查看复查报告",r.review):"")];
 });
 return '<section id="archiveRestore"><h3>文件恢复去向</h3><p>'+esc(Path)+'</p>'+
  '<p class="hint">位置来自发布记录。复查结果仅反映当次检查，文件之后可能变化。如需确认现状，请在恢复结果中重新复查。</p>'+
  '<div class="pager">'+button("archive-review-show","返回原复查报告",Review)+
  button("archive-file-toggle",Published?"显示全部尝试":"仅看已发布")+button("archive-file-refresh","刷新去向")+"</div>"+
  table(Published?"已发布位置":"恢复和重试",["提交时间 / 任务","来源池 → 隔离目标 / 相对路径","恢复状态","最近一次复查","详情"],rows,Published?"尚无已发布位置":"尚未尝试恢复此文件")+
  '<div class="pager">'+(pages.length>1?button("archive-file-prev","上一页"):"")+"第 "+pages.length+" 页"+
  (Next?button("archive-file-next","下一页"):"")+(rows.length?button("archive-file-export","导出本页 JSON"):"")+"</div></section>";
}

function reviewHTML({Run:r,Result:x,Next,Stored,Truncated,Repairs,Coverage,FileStates},{filter="all",query="",pending=false,limit=1000,pages=[""],chosen=new Map()}={}){
 let body="";
 if(x){
  const rows=[];
  x.Issues.forEach((item,i)=>{
   const index=item.Index??i;
   const status={active:"排队或执行中",partial:"已发布有提示",succeeded:"恢复成功"}[FileStates?.[index]]||"待恢复";
   rows.push([esc(item.Path),item.Kinds.map(k=>esc(reviewKinds[k]||k)).join("、"),
    item.Recoverable?'<label><input type="checkbox" class="review-file" value="'+index+'"'+(chosen.has(index)?" checked":"")+'> 选择</label>':"仅核对",
    item.Recoverable?(Coverage?status+" ":"")+button("archive-file-history","恢复去向",index):"—"]);
  });
  body=table("复查结果",["一致 / 预期条目","差异条目（含额外）","跳过链接","内容校验通过"],[
   [esc(x.Matched)+" / "+esc(x.Expected),esc(x.Differences),esc(x.Skipped),esc(x.VerifiedFiles)+" 个文件 · "+size(x.VerifiedBytes)]
  ]);
  if(x.Differences){
   if(Truncated)body+='<p class="alert">旧报告仅保存 '+esc(Stored)+' 条差异，重新复查可生成完整明细。</p>';
   body+='<div class="pager"><label>相对路径包含<input id="reviewQuery" type="search" value="'+esc(query)+'"></label>'+
    button("archive-review-search","搜索路径")+button("archive-review-reset","重置筛选")+"</div>"+
    '<div class="pager">'+button("archive-review-filter","全部","all",filter==="all"?"primary":"")+
    Object.entries(x.Counts).map(([k,n])=>button("archive-review-filter",esc(reviewKinds[k]||k)+" · "+esc(n),k,filter===k?"primary":"")).join("")+"</div>"+
    reviewCoverageHTML(Coverage,pending,r.id,limit)+
    '<div class="pager">'+(x.Issues.some(i=>i.Recoverable)?button("archive-review-page-add","选中本页文件")+button("archive-review-page-remove","取消本页选择"):"")+
    (Truncated||pending?"":button("archive-review-add-all","选中全部匹配文件"))+"</div>"+
    table(pending?"待恢复文件":"差异明细",["相对路径","差异","重新恢复","恢复进度与去向"],rows,"当前明细中没有该类条目")+
    '<div class="pager">'+(pages.length>1?button("archive-review-prev","上一页"):"")+"第 "+pages.length+" 页 · 本页 "+rows.length+" 条"+
    (Next?button("archive-review-next","下一页",Next):"")+"</div>"+
    '<p class="hint">批量选择只加入可恢复的普通文件，保留已有选择并去重。分类计数和导出覆盖整份报告。</p>'+
    '<div class="pager" id="reviewChoices">'+reviewChoices(chosen)+"</div>"+
    (chosen.size||x.Issues.some(i=>i.Recoverable) ? button("archive-review-repair","预览重新恢复",r.id,"primary") : "");
  }
 }
 return '<section id="archiveRestore"><h3>隔离目录复查</h3><p>'+esc(r.pool)+" · "+esc(r.origin)+" → "+esc(r.destination)+" / archive-"+esc(r.run)+"</p>"+
  "<p>"+when(r.created)+" · "+badge(r.state)+" "+progress(r)+"</p>"+body+reviewRepairsHTML(Repairs)+
  '<div class="pager">'+button("archive-report","返回恢复详情",r.run)+
  (["running","queued"].includes(r.state)?button("archive-review-cancel","取消复查",r.id):"")+
  (!active(r)?button("archive-review-export","导出复查 JSON"):"")+"</div></section>";
}
