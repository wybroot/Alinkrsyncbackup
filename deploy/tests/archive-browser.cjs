"use strict";
const assert = require("node:assert/strict");
const { execFileSync, spawn } = require("node:child_process");
const { randomBytes } = require("node:crypto");
const { once } = require("node:events");
const fs = require("node:fs");
const net = require("node:net");
const os = require("node:os");
const path = require("node:path");
const { setTimeout: sleep } = require("node:timers/promises");
const { chromium } = require("playwright-core");

const binary = process.env.ALINKBACKUP_BIN || path.resolve(__dirname, "../../bin/alinkbackup");

async function waitUntil(check, label) {
  const deadline = Date.now() + 90000;
  do {
    if (await check()) return;
    await sleep(600);
  } while (Date.now() < deadline);
  throw Error("Timeout waiting for " + label);
}

async function main() {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "alink-browser-"));
  const file = name => path.join(root, name);
  const dir = name => {
    fs.mkdirSync(file(name), { mode: 0o700 });
    return file(name);
  };
  const config = (name, obj) => {
    fs.writeFileSync(file(name), JSON.stringify(obj), { mode: 0o600 });
    return file(name);
  };
  const args = (cmd, ...opts) => [cmd, "-state", file("state"), ...opts];
  const cli = (opts, input = "") => execFileSync(binary, opts, { input, timeout: 30000, encoding: "utf8" });
  const password = randomBytes(24).toString("hex");
  const errors = [];
  let browser, server, page;
  try {
    const src = dir("src"), dest = dir("out");
    fs.writeFileSync(path.join(src, "报告"), "only this file");
    fs.writeFileSync(path.join(src, "不选"), Buffer.alloc(256 * 1024, 42));
    const series = Array.from({length:105}, (_,i) => "合同_" + String(i).padStart(3,"0"));
    const seriesDir = path.join(src, "合同目录");
    fs.mkdirSync(seriesDir);
    for(const name of series) fs.writeFileSync(path.join(seriesDir,name), name);
    cli(args("init", "-pool", file("primary")));
    cli(args("primary-add", "-name", "cold", "-pool", file("cold")));
    fs.writeFileSync(path.join(src, "000.tmp"), "excluded");
    cli(args("user", "-name", "boss", "-role", "admin", "-scope", "*"), password + "\n");
    const sources = config("sources.json", { web: { Local: src } });
    const destinations = config("destinations.json", {
      safe: { Root: dest, Work: dir("work"), Allow: ["boss"], Isolated: true }
    });
    const pools = {};
    for (const key of ["vault", "mirror"]) {
      pools[key] = { Driver: "local", Root: dir(key) };
      const targets = config("targets.json", pools);
      pools[key].ID = JSON.parse(cli(args("pool-init", "-targets", targets, "-target", key))).ID;
    }
    const probe = net.createServer().listen(0, "127.0.0.1");
    await once(probe, "listening");
    const address = "127.0.0.1:" + probe.address().port;
    await new Promise(resolve => probe.close(resolve));
    server = spawn(binary, args("serve", "-listen", address, "-sources", sources,
      "-destinations", destinations, "-targets", config("targets.json", pools)), { stdio: ["ignore", "ignore", "inherit"] });
    const url = "http://" + address;
    await waitUntil(async () => {
      assert.equal(server.exitCode, null, "server exited");
      return fetch(url, { method: "GET" }).then(async r => { await r.text(); return r.ok; }, () => false);
    }, "server");
    browser = await chromium.launch({ executablePath: process.env.CHROMIUM_BIN || undefined });
    page = await browser.newPage();
    page.on("pageerror", e => errors.push(e.message));
    page.on("dialog", d => d.accept());
    page.setDefaultTimeout(60000);
    await page.goto(url, { waitUntil: "domcontentloaded" });
    await page.locator("#login [name=Name]").fill("boss");
    await page.locator("#login [name=Password]").fill(password);
    await page.locator("#login button").click();
    await page.locator("#app").waitFor();

    // Prepare two real copies via the authenticated web API.
    const request = (endpoint, body) => page.evaluate(([endpoint, body]) =>
      api(endpoint, body === undefined ? "GET" : "POST", body), [endpoint, body]);
    await request("hosts", { Name: "文件主机", Host: "web" });
    const job = await request("jobs", { Name: "文档备份", Host: "web", Cron: "0 2 * * *", Zone: "Asia/Shanghai", Enabled: false });
    const base = "jobs/" + job.id;
    await page.evaluate(() => refresh());
    await page.locator('nav [data-id="jobs"]').click();
    await page.locator('[data-do="plan-options"]').click();
    await page.locator('#planOptions [name="Primary"]').selectOption("cold");
    await page.locator('#planOptions [name="Exclude"]').fill("*.tmp");
    await page.locator("#sampleRules").click();
    await page.locator("#ruleSamples").getByText("000.tmp", { exact: true }).waitFor();
    await page.locator("#planOptions button.primary").click();
    await page.locator("#planOptions").waitFor({state:"hidden"});
    assert.equal((await request(base+"/lifecycle")).Config.Options.Primary, "cold");
    for (const target of ["vault", "mirror"]) {
      await request("targets/" + target + "/probe", {});
      await request(base + "/replicas", { Target: target });
      if (target === "vault") await request(base + "/runs", {});
      await waitUntil(async () => (await request("archive-points")).Items.some(r => r.pool === target), target);
    }

    const versions = fs.readdirSync(file("cold/snapshots"));
    assert.equal(versions.length, 1);
    const tree = path.join(file("cold/snapshots"), versions[0], "tree");
    assert.ok(fs.existsSync(path.join(tree, "报告")));
    assert.ok(!fs.existsSync(path.join(tree, "000.tmp")));
    const action = (op, parent = page) => parent.locator('[data-do="' + op + '"]');
    const row = text => page.locator("#detail tbody tr").filter({ hasText: text });
    await page.locator('nav [data-id="versions"]').click();
    await action("archive-open").click();
    await action("archive-files", row("vault")).click();
    await action("archive-pick", row("报告")).click();
    await page.getByRole("button", { name: /预览所选 · 1/ }).click();
    await action("archive-apply").waitFor();
    fs.renameSync(file("vault"), file("offline"));
    await action("archive-apply").click();
    await action("archive-report", row(/vault/).filter({ hasText: "失败" })).click();
    await action("archive-retry").waitFor();
    fs.renameSync(file("offline"), file("vault"));
    await action("archive-retry").click();
    await action("archive-apply").waitFor();
    await page.getByText(/重试原任务 archive-/).waitFor();
    fs.renameSync(file("vault"), file("offline"));
    await action("archive-apply").click();
    await page.getByRole("button", { name: "查看原任务" }).waitFor();
    await action("archive-alt-restore").click();
    await action("archive-alt-check", row("mirror")).waitFor();
    fs.renameSync(file("mirror"), file("mirror-offline"));
    await action("archive-alt-check", row("mirror")).click();
    await row("无法核对副本清单").waitFor();
    assert.equal((await request("archive-restores")).Items.length, 2);
    fs.renameSync(file("mirror-offline"), file("mirror"));
    await action("archive-alt-check", row("mirror")).click();
    await row("签名清单通过").waitFor();
    await action("archive-alt-preview").click();
    await action("archive-apply").click();
    await page.getByText(/读回通过 1 个文件/).waitFor();
    const download = page.waitForEvent("download");
    await action("archive-export").click();
    const report = JSON.parse(fs.readFileSync(await (await download).path(), "utf8"));
    assert.equal(report.Run.state, "succeeded");
    assert.equal(report.Run.pool, "mirror");
    assert.equal(report.Run.reference, "1");
    assert.equal(report.Run.copy, "2");
    assert.ok(report.Run.retryOf);
    const prior = await request("archive-restores/" + report.Run.retryOf);
    assert.equal(prior.Run.state, "failed");
    assert.equal(prior.Run.pool, "vault");
    assert.ok(prior.Run.retryOf);
    assert.deepEqual(prior.Scope.Paths, ["报告"]);
    assert.equal(prior.NextRetry.id, report.Run.id);
    assert.equal(prior.RetryAvailable, false);
    await page.getByRole("button", { name: "查看原任务" }).click();
    await page.getByRole("button", { name: "查看重试任务" }).waitFor();
    assert.equal(await action("archive-retry").count(), 0);
    await page.getByRole("button", { name: "查看重试任务" }).click();
    await page.getByText(/读回通过 1 个文件/).waitFor();
    await action("archive-history").click();
    await page.getByRole("button", { name: "重试任务", exact: true }).click();
    await page.locator("#detail tbody tr").nth(1).waitFor();
    await waitUntil(async () => await page.locator("#detail tbody tr").count() === 2, "retry filter");
    assert.equal(await row("mirror").count(), 1);
    await page.getByRole("button", { name: "失败或中断" }).click();
    await waitUntil(async () => await row("vault").count() === 2, "failure filter");
    assert.equal(await row("mirror").count(), 0);
    assert.deepEqual(report.Scope.Paths, ["报告"]);
    assert.equal(report.Result.VerifiedFiles, 1);
    const restored = path.join(dest, "archive-" + report.Run.id);
    assert.deepEqual(fs.readdirSync(restored), ["报告"]);
    assert.equal(fs.readFileSync(path.join(restored, "报告"), "utf8"), "only this file");
    assert.equal(report.Progress.VerifiedBytes, Buffer.byteLength("only this file"));
    const setLimit = async rate => {
      const base = (await request("dashboard?settings=1")).settings[0];
      await request("settings/apply", { Base: base.ID, Values: { ...base.Values, CopyKiB: rate }, Current: password });
    };
    // Throttle the disposable server so the worker remains in its transfer stage.
    await setLimit(1);
    await page.keyboard.press("Escape");
    await action("archive-open").click();
    await action("archive-files", row("mirror")).click();
    await action("archive-pick", row("报告")).click();
    await page.getByRole("button", { name: /预览所选 · 1/ }).click();
    await action("archive-apply").click();
    await action("archive-stop").waitFor();
    const stopID = await action("archive-stop").getAttribute("data-id");
    await action("archive-stop").click();
    await page.getByText(/重试会按原范围从头恢复/).waitFor();
    const stopped = await request("archive-restores/" + stopID);
    assert.equal(stopped.Run.state, "stopped");
    assert.equal(stopped.Result, null);
    assert.equal(stopped.Progress.VerifiedFiles, 0);
    assert.equal(fs.existsSync(path.join(dest, "archive-" + stopID)), false);
    assert.deepEqual(fs.readdirSync(file("work")), []);
    await setLimit(0);
    await action("archive-retry").click();
    await action("archive-apply").click();
    await page.getByText(/读回通过 1 个文件/).waitFor();
    const child = (await request("archive-restores/" + stopID)).NextRetry;
    assert.equal(child.state, "succeeded");
    const retryDir = path.join(dest, "archive-" + child.id);
    assert.deepEqual(fs.readdirSync(retryDir), ["报告"]);
    assert.equal(fs.readFileSync(path.join(retryDir, "报告"), "utf8"), "only this file");
    await action("archive-history").click();
    await page.getByRole("button", { name: "停止或取消" }).click();
    await waitUntil(async () => await page.locator("#detail tbody tr").count() === 1, "stop filter");
    assert.equal(await row(stopID).count(), 1);
    await action("archive-report", row(stopID)).click();
    await page.getByRole("button", { name: "查看重试任务" }).click();
    await action("archive-review-start").click();
    await page.getByText(/所选条目复查通过/).waitFor();
    await page.getByRole("button", { name: "返回恢复详情" }).click();
    fs.writeFileSync(path.join(retryDir, "报告"), "Only this file");
    fs.writeFileSync(path.join(retryDir, "额外"), "keep");
    await action("archive-review-start").click();
    await action("archive-review-export").waitFor();
    const reviewDownload = page.waitForEvent("download");
    await action("archive-review-export").click();
    const review = JSON.parse(fs.readFileSync(await (await reviewDownload).path(), "utf8"));
    assert.equal(review.Result.Counts.content, 1);
    assert.equal(review.Result.Extra, 1);
    assert.equal(review.Run.run, child.id);
    await page.getByRole("button", { name: /内容变化 · 1/ }).click();
    await row("报告").getByRole("checkbox").check();
    await action("archive-review-repair").click();
    await action("archive-apply").click();
    await page.getByText(/读回通过 1 个文件/).waitFor();
    await page.getByRole("button", { name: "来源复查报告" }).waitFor();
    const repaired = (await request("archive-restores")).Items[0];
    const repairedDir = path.join(dest, "archive-" + repaired.id);
    assert.deepEqual(fs.readdirSync(repairedDir), ["报告"]);
    assert.equal(fs.readFileSync(path.join(repairedDir, "报告"), "utf8"), "only this file");
    assert.equal(fs.readFileSync(path.join(retryDir, "报告"), "utf8"), "Only this file");
    assert.equal(fs.readFileSync(path.join(retryDir, "额外"), "utf8"), "keep");
    await action("archive-history").click();
    await page.getByRole("button", { name: "复查待核对" }).click();
    await page.locator('#detail [data-do="archive-filter"][data-id="differences"].primary').waitFor();
    assert.equal(await page.locator("#detail tbody tr").count(), 1);
    assert.equal(await row(child.id).count(), 1);
    // Restore a separate directory and remove all 105 files in the disposable copy.
    const mirror = "archive-points/" + report.Run.copy;
    const plan = await request(mirror + "/selection", { Target: "safe", Paths: ["合同目录"] });
    const bulk = await request(mirror + "/apply", { Token: plan.Token });
    await waitUntil(async () => (await request("archive-restores/" + bulk.id)).Run.state === "succeeded", "bulk restore");
    const bulkDir = path.join(dest, "archive-" + bulk.id, "合同目录");
    for(const name of series) fs.unlinkSync(path.join(bulkDir,name));
    await page.locator('[data-do="archive-filter"][data-id="all"]').click();
    await action("archive-report", row(bulk.id)).click();
    await action("archive-review-start").click();
    await page.getByRole("button", {name:"缺失 · 105"}).click();
    await page.locator('[data-do="archive-review-filter"][data-id="missing"].primary').waitFor();
    await row(series[0]).getByRole("checkbox").check();
    await action("archive-review-next").click();
    await row(series[104]).getByRole("checkbox").check();
    await action("archive-review-prev").click();
    await row(series[0]).getByRole("checkbox").waitFor();
    assert.equal(await row(series[0]).getByRole("checkbox").isChecked(),true);
    await page.locator("#reviewQuery").fill("合同_103");
    await action("archive-review-search").click();
    await row(series[103]).getByRole("checkbox").waitFor();
    await page.getByText("已选 2 / 1000", {exact:true}).waitFor();
    const bulkDownload = page.waitForEvent("download");
    await action("archive-review-export").click();
    const exported = JSON.parse(fs.readFileSync(await (await bulkDownload).path(),"utf8"));
    assert.equal(exported.Result.Issues.length, exported.Result.Differences);
    assert.equal(exported.Result.Counts.missing, 105);
    assert.deepEqual(exported.Result.Issues.map(i=>i.Index),Array.from({length:exported.Stored},(_,i)=>i));
    await action("archive-review-repair").click();
    await action("archive-apply").click();
    await page.getByText(/读回通过 2 个文件/).waitFor();
    const selected = (await request("archive-restores")).Items[0];
    const recovered = path.join(dest, "archive-" + selected.id, "合同目录");
    assert.deepEqual(fs.readdirSync(recovered).sort(), [series[0],series[104]]);
    for(const name of [series[0],series[104]])assert.equal(fs.readFileSync(path.join(recovered,name),"utf8"),name);
    assert.deepEqual(fs.readdirSync(bulkDir),[]);
    await page.getByRole("button", { name:"来源复查报告" }).click();
    await action("archive-review-reset").click();
    await page.locator('[data-do="archive-review-filter"][data-id="all"].primary').waitFor();
    await action("archive-review-clear").click();
    await page.getByRole("button", { name:"缺失 · 105" }).click();
    await page.locator('[data-do="archive-review-filter"][data-id="missing"].primary').waitFor();
    await action("archive-review-page-add").click();
    await page.getByText("已选 100 / 1000", {exact:true}).waitFor();
    await action("archive-review-page-remove").click();
    await page.getByText("已选 0 / 1000", {exact:true}).waitFor();
    // Two paths have already been published in an earlier manual recovery.
    await action("archive-review-pending").click();
    await page.getByRole("button", {name:"显示全部差异"}).waitFor();
    assert.equal(await row(series[0]).count(),0);
    await page.locator("#reviewLimit").fill("3");
    await action("archive-review-batch").click();
    await page.getByText(/待恢复 103 个文件，本批 3 个，成功后预计剩余 100 个/).waitFor();
    await action("archive-apply").click();
    await page.getByText(/读回通过 3 个文件/).waitFor();
    const nextBatch=(await request("archive-restores")).Items[0];
    const nextDir=path.join(dest,"archive-"+nextBatch.id,"合同目录");
    assert.deepEqual(fs.readdirSync(nextDir).sort(),series.slice(1,4));
    await page.getByRole("button", { name:"来源复查报告" }).click();
    await page.getByRole("button", {name:"显示全部差异"}).waitFor();
    assert.equal(await row(series[1]).count(),0);
    assert.equal((await request("restore-reviews/"+exported.Run.id)).Coverage.Pending,100);
    await action("archive-review-pending").click();
    await action("archive-review-add-all").click();
    await page.getByText("已选 105 / 1000", {exact:true}).waitFor();
    await action("archive-review-repair").click();
    await page.getByText(/选中 105 个路径/).waitFor();
    await action("archive-apply").click();
    await page.getByText(/读回通过 105 个文件/).waitFor();
    const batch = (await request("archive-restores")).Items[0];
    const batchDir = path.join(dest,"archive-"+batch.id,"合同目录");
    assert.deepEqual(fs.readdirSync(batchDir).sort(),series);
    for(const name of series)assert.equal(fs.readFileSync(path.join(batchDir,name),"utf8"), name);
    assert.deepEqual(fs.readdirSync(bulkDir),[]);
    await page.getByRole("button", { name:"来源复查报告" }).click();
    await page.getByRole("button", {name:"查看恢复结果"}).nth(1).waitFor();
    assert.equal(await action("archive-review-batch").count(),0);
    const complete=(await request("restore-reviews/"+exported.Run.id)).Coverage;
    assert.equal(complete.Completed,105);
    assert.equal(complete.Pending,0);
    await row(batch.id).getByRole("button",{name:"查看恢复结果"}).click();
    await action("archive-review-start").click();
    await page.getByText(/所选条目复查通过/).waitFor();
    await page.getByRole("button",{name:"返回恢复详情"}).click();
    await page.getByRole("button",{name:"来源复查报告"}).click();
    await row(series[0]).getByRole("checkbox").check();
    await action("archive-file-history",row(series[0])).click();
    await row(batch.id).getByText(/该文件一致/).waitFor();
    await row(selected.id).getByText(/未复查/).waitFor();
    await action("archive-file-toggle").click();
    await page.getByRole("button",{name:"显示全部尝试"}).waitFor();
    const fileDownload=page.waitForEvent("download");
    await action("archive-file-export").click();
    const trace=JSON.parse(fs.readFileSync(await (await fileDownload).path(),"utf8"));
    assert.equal(trace.Published,true);
    assert.equal(trace.Review,exported.Run.id);
    assert.equal(trace.Path,"合同目录/"+series[0]);
    assert.deepEqual(trace.Items.map(x=>x.id),[batch.id,selected.id]);
    assert.deepEqual(trace.Items.map(x=>x.check),["matched","unchecked"]);
    for(const item of trace.Items){
      assert.equal(item.relative,"archive-"+item.id+"/"+trace.Path);
      assert.equal(fs.readFileSync(path.join(dest,item.relative),"utf8"),series[0]);
    }
    await page.getByRole("button",{name:"返回原复查报告"}).click();
    await action("archive-file-history",row(series[0])).waitFor();
    assert.equal(await row(series[0]).locator(".review-file").isChecked(),true);
    // Only one of the three published directories has been reviewed so far.
    await action("archive-dir-open").click();
    await page.getByText("已通过 1 / 3 个目录",{exact:true}).waitFor();
    assert.equal(await page.locator(".review-dir").count(),2);
    await action("archive-dir-select").click();
    assert.equal(await page.locator(".review-dir:checked").count(),2);
    await action("archive-dir-clear").click();
    assert.equal(await page.locator(".review-dir:checked").count(),0);
    fs.unlinkSync(path.join(nextDir,series[1]));
    await action("archive-dir-select").click();
    await action("archive-dir-preview").click();
    await page.getByText(/2 个目录 · 5 个文件 · 预计读取/).waitFor();
    await action("archive-dir-apply").click();
    await page.locator('[data-do="archive-dir-filter"][data-id="all"].primary').waitFor({timeout:90000});
    await page.getByText("已通过 2 / 3 个目录",{exact:true}).waitFor();
    const dirDownload=page.waitForEvent("download");
    await action("archive-dir-export").click();
    const dirs=JSON.parse(fs.readFileSync(await (await dirDownload).path(),"utf8"));
    assert.equal(dirs.Review,exported.Run.id);
    assert.equal(dirs.Filter,"all");
    assert.equal(dirs.Counts.passed,2);
    assert.equal(dirs.Counts.different,1);
    assert.equal(dirs.Counts.pending,0);
    assert.equal(dirs.Items.find(x=>x.id===nextBatch.id).status,"different");
    assert.equal(dirs.Items.find(x=>x.id===selected.id).status,"passed");
    await page.locator('[data-do="archive-dir-filter"][data-id="different"]').click();
    await page.locator('[data-do="archive-dir-filter"][data-id="different"].primary').waitFor();
    assert.equal(await action("archive-review-show",row(nextBatch.id)).count(),1);
    await action("archive-review-show",row(nextBatch.id)).click();
    await row(series[1]).getByText("缺失",{exact:true}).waitFor();
    await page.keyboard.press("Escape");
    await page.locator('nav [data-id="audit"]').click();
    await action("audit-next").click();
    await action("audit-prev").click();
    await page.locator('#auditForm [name="action"]').fill("修改主池与采集规则");
    await page.locator("#auditForm button.primary").click();
    await page.locator("#body tbody tr").getByText("修改主池与采集规则",{exact:true}).waitFor();
    assert.equal(await page.locator("#body tbody tr").count(),1);
    for (const fmt of ["json","csv"]){
      const fileReady=page.waitForEvent("download");
      await action("audit-"+fmt).click();
      const text=fs.readFileSync(await (await fileReady).path(),"utf8");
      assert.ok(text.includes(job.id));
      if(fmt==="json") assert.equal(JSON.parse(text).length,1);
      else assert.equal(text.trim().split("\n").length,2);
    }
    assert.deepEqual(errors, []);
    console.log(JSON.stringify({ chromium: browser.version(), primary: "cold", exclusionChecked: true, auditExports: ["csv","json"], original: "failed", samePoolRetry: prior.Run.state, retryLinks: 2, filtersChecked: true, retry: report.Run.state,
      source: report.Run.pool, offlineDetected: true, manifestChecked: true, verifiedFiles: report.Result.VerifiedFiles,
      exportedIssues: exported.Stored, crossPageFiles: 2, bulkRepairFiles: series.length, bulkRecheck: "succeeded", directoryReviews: dirs.Counts, fileLocations: trace.Items.length, fileCheck: trace.Items[0].check, nextBatchFiles: 3, pending: complete.Pending,
      reviewDifferences: review.Result.Differences, selectedRepair: repaired.state, originalPreserved: true,
      stop: stopped.Run.state, retryAfterStop: child.state, otherFilesRestored: 0, pageErrors: errors.length }));
  } catch (error) {
    if (page && !page.isClosed()) console.error(await page.locator("#error,#dialogError,#detail").allTextContents(), errors);
    throw error;
  } finally {
    if (browser) await browser.close();
    if (server && server.exitCode === null && server.signalCode === null) {
      const stopped = once(server, "exit");
      server.kill();
      const timer = setTimeout(() => server.kill("SIGKILL"), 5000);
      await stopped;
      clearTimeout(timer);
    }
    fs.rmSync(root, { recursive: true, force: true });
  }
}
main().catch(e => { console.error(e); process.exitCode = 1; });
