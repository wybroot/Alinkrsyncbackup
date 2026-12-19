# 16 Windows 静态文件备份与恢复 · M7 预览

[项目入口](../README.md) · [扩展计划](07-数据源扩展与恢复.md) · [异地复制](13-M4多存储与异地复制.md) · [安装与恢复](14-M5恢复与部署.md)

## 适用范围

按首次试用需求，同时覆盖桌面和服务器两类环境。两种来源都保存文件内容、目录结构、空目录、零字节文件及文件和目录的最后修改时间。仅适合采集窗口内停止写入的目录。两次检查可检测变化，无法保证同一时点的跨文件一致性。数据库、虚拟磁盘和持续写入的数据请走专用流程。

| 现场条件 | 在哪里读数据 | 谁发起 | 恢复交付 |
| --- | --- | --- | --- |
| Windows x64 可运行免安装工具 | 工具读取本机目录，生成签名批次 | 控制端签发凭证，现场通过既有受限通道传递 | 原机或指定 Windows 机器的新目录 |
| 只有 SMB 读取权限 | Linux 节点通过 rsync 读取已挂载的只读共享 | 控制台计划或 CLI，无需作业凭证 | 独立 Windows 机器或 Linux 隔离目录，源共享始终只读 |

当前无 VSS、ACL、SID 映射、备用数据流、硬链接关系、文件属性及创建时间还原。仅采集默认数据流，无法据此判断有没有丢失备用流。目标目录使用当地权限策略。采集工具拒绝重解析点，SMB 只能识别挂载后暴露的类型，应选不含目录联接、跨卷引用或嵌套挂载的独立共享。对需要完整 NTFS 保真的数据暂缓接入。

## 构建与自检

使用已解压的 M7 试用包可直接运行后两条自检。源码构建在 Linux AMD64 执行，依赖与 [M5](14-M5恢复与部署.md) 相同。

```sh
go build -buildvcs=false -trimpath -o bin/alinkbackup ./cmd/alinkbackup
go build -buildvcs=false -trimpath -o bin/alinkwindows-linux-amd64 ./cmd/alinkwindows
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -buildvcs=false -trimpath -o bin/alinkwindows.exe ./cmd/alinkwindows
python3 -B deploy/package.py
python3 -B deploy/check_install.py
python3 -B deploy/check_windows.py
```

试用包中脚本与程序同级，运行 `python3 -B check_install.py`、`python3 -B check_windows.py`。后者使用 Linux 版同源程序模拟采集和恢复。进入实际环境前核对包摘要，再用 `Get-FileHash -Algorithm SHA256 .\alinkwindows.exe` 与可信的 `alinkwindows.exe.sha256` 比对。Windows 程序未做发行者代码签名。

服务已运行时可签发作业凭证。需要独占主池的 CLI 命令应在服务停止后执行，或直接用 Web 发起同一操作。示例假设已建立控制目录 `/srv/alink/state`，部署时替换实际路径。升级仍使用 catalog v4。应先保留控制备份，M7 新增的 Windows 版本含新的签名字段，旧版本程序不能验证这些版本。

## 路径一 · 免安装工具

1. 每台机器使用独立接收区。按 `windows.example.json` 的 `office-files` 设置 `Windows` 为计算机名、`Local` 为备份节点的完整批次目录。父目录由受信任的接收程序管理，传输账号无权访问控制目录和快照池。首次登记可预建空的 `current` 用于连通性检查。控制台在“备份任务”显示用于签发凭证的任务 ID，CLI 示例使用 `docs`。两者应按实际任务选其一。
2. 在节点用服务账户签发单批凭证，输出文件所在目录必须已存在且为 0700。只通过已有的私密、可认证通道将凭证交给该机器。不可放进源目录或接收区。凭证内的私钥仅限本次使用，控制目录保存公钥。持有凭证的人可以代该主机签名，主机名校验无法替代通道认证。

```sh
./alinkbackup win-ticket -state /srv/alink/state -job docs -windows OFFICE-PC \
  -to /srv/alink/tickets/docs-001.json
```

3. 确认双方时钟同步，使用受限账户在 Windows PowerShell 执行。输入目录须只读可遍历，输出父目录与凭证目录都应通过 ACL 限制访问。成功时命令退出码为 0，并返回清单摘要。采集期间保留至少一份全量数据的暂存空间。

```powershell
.\alinkwindows.exe collect -source D:\Documents -ticket D:\Tickets\docs-001.json -to D:\PrivateStage\docs-001
if ($LASTEXITCODE -ne 0) { throw '采集失败，停止传输' }
```

4. 用已有传输工具完整传送 `docs-001`，包含 `ready.json` 和 `files` 下的所有内容与空目录。先传入同一文件系统的新目录，传完后由受信任的接收程序在备份窗口外将旧 `current` 移开，新目录改名为 `current`。不允许向运行中任务的来源持续写入。断线仅续传该未发布目录。凭证、采集和传输目前由现场任务编排，Web 计划只负责接收后的入库。用完及时清除两端私密凭证。
5. 在 Web 立即备份或按计划执行。独立 CLI 演练可用下列命令。

```sh
./alinkbackup backup -state /srv/alink/state -job docs -windows OFFICE-PC \
  -source /srv/alink/inbox/office/current
```

预览默认凭证有效期为 6 小时，覆盖采集、传输和入库检查。每个任务只保留一份当前公钥，重新签发会替换旧公钥。已有入库操作结束前不要再次签发。相同批次只能成功一次。若传输失败且凭证仍有效，可补传同一批次再重试。过期需重新签发并采集。来源探测仅验证目录可读，签名和内容检查在备份时执行。

## 路径二 · 只读 SMB

按 `windows.example.json` 的 `server-share` 设置。由系统管理员将 `//FILE01/Docs` 只读挂载到 `/mnt/alink-docs`，使用独立只读账户。服务进程必须能看到同一挂载。来源 JSON 不保存口令。预览要求准确的共享根挂载点，路径、共享名不含空格，主机与 `Windows` 匹配。请按实际使用方式删除示例中未启用的来源。

```sh
./alinkbackup serve -check -state /srv/alink/state -sources windows.example.json
./alinkbackup backup -state /srv/alink/state -job shared-docs \
  -windows FILE01 -smb //FILE01/Docs -source /mnt/alink-docs
```

通过 `statx` 和 `/proc/self/mountinfo` 检查挂载 ID、文件系统类型、只读标记和共享名。检查失败即中止，禁止退回普通本地目录。先对源目录取清单，rsync 传输后再次核对源和挂载，再比对暂存内容。需预算额外的全量读取，并在试点测量 SMB 读取时长、网络流量和备份窗口。

## 入库、异地复制与恢复

两条路径都生成 `alink-windows-static-v1` 批次。清单使用 UTF-8、相对路径、UTC 时间、大小和 SHA-256。接收时核对文件及目录集合、类型、字节数和摘要。拒绝保留名、大小写冲突、尾点或尾空格、路径穿越及空来源。预览限制清单 64 MiB、相对路径 3500 个 UTF-8 字节、单段 255 字节。还要满足所在系统实际路径限制。

主池对已暂存内容签名并读回验证，签名版本的 `Export.ManifestSHA256` 固定本次清单。数据时间取采集开始时间。重复批次、时间倒退和异常大量缺失均不发布。控制台显示任务阶段、rsync 传输进度、数据时间和批次号。外部传输进度由现场工具显示。可另建副本任务，按已发布版本复制并独立读回，重试无需连接 Windows。

恢复时选择整个版本。保留完整的 `ready.json` 与 `files` 结构。主池用 `verify` 取得可信的 `Export.ManifestSHA256`，异地独立恢复用 [archive-verify](13-M4多存储与异地复制.md) 获取同一字段。将该值通过受信任通道交给恢复操作员，不能直接信任传输包自报的哈希。

```sh
./alinkbackup verify -state /srv/alink/state -id "$VERSION"
./alinkbackup restore -state /srv/alink/state -id "$VERSION" -to /srv/alink/recovery/batch-001
```

将批次复制到恢复机的受限目录，使用核验得到的摘要。原机和另一台机器都使用尚不存在的隔离目标。不能运行工具的环境可在 Linux 先用 `./alinkwindows-linux-amd64 restore` 执行相同参数，再按现场授权交付并在最终目标复核时间。

```powershell
$Expected = Read-Host '请输入已验证版本的 ManifestSHA256'
.\alinkwindows.exe restore -batch D:\Recovery\batch-001 -sha256 $Expected -to D:\Recovery\Documents-001
if ($LASTEXITCODE -ne 0) { throw '恢复未通过验证' }
```

恢复先写临时目录，由内向外设置修改时间，再读回全部内容和时间。目标已存在、时间精度不足或内容不符会失败。成功后确认业务文件可用并另行授权上线。仅下载 `files` 中的单个文件可获取内容，完整目录和时间恢复需按批次执行。

## 验收记录和下一步

| 场景 | 本轮结果 |
| --- | --- |
| Linux 上执行共同采集核心、实际 rsync、Web 内部请求和 CLI | 通过。含中文文件、空目录、零字节、修改时间、拒绝过期凭证、重放、篡改、额外文件及覆盖 |
| 将源、接收区、主池和控制目录移出后，从本地第二池恢复 | 通过。以独立可信配置校验版本并完成内容恢复 |
| 模拟挂载信息、只读条件、挂载替换及普通目录冒充共享 | 通过。真实 SMB 会话与断线仍待验证 |
| Windows Server 2019、2022、2025 和 Windows 10、11 x64 | 程序已交叉编译，尚未进行实机验收 |

每种系统至少各做一次采集和异机恢复。核对中文、长路径、空目录、修改时间和 SHA-256。锁定不可读文件、拒绝访问、目录联接、凭证过期、断网、挂载切换、空间不足和目标重名均需验证失败后无新可用版本或无恢复成品。记录系统版本、文件系统、数据量、耗时和错误码。VSS、权限和备用流作为后续独立验收项。
