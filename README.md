# AlinkRsyncBackup

**用 rsync 做版本备份，在中文 Web 控制台里找回文件。**

给 Linux 服务器上的目录设定备份计划。文件被误删或覆盖后，可以按时间选择版本，比较变化，只把需要的文件恢复到隔离目录。还可以把已完成的版本复制到异地，在主存储不可用时从副本恢复。

[快速试用](#快速试用) · [启动控制台](#启动控制台) · [配置数据源和副本](#配置数据源和副本) · [Apache-2.0](LICENSE)

![控制台概览，展示备份任务、可用空间和待执行的恢复演练](assets/console.png)

## 从备份到恢复

| 场景 | 可以做什么 |
| --- | --- |
| 每天备份同一批文件 | 配置定时任务和保留策略。未变化的文件通过硬链接复用，每个版本都能独立浏览。 |
| 确认异地副本可用 | 复制任务只读取已发布的版本。查看传输进度和读回校验结果，失败后可以单独重试。 |
| 找回误删的文件 | 打开当前版本，选择比较基准，筛选「已删除」并搜索相对路径。点击「查看基准版本」，核对版本时间并勾选文件预览恢复。 |
| 检查恢复结果 | 安排恢复演练，查看校验和告警记录。主备份、异地复制和恢复演练各自记录结果。 |

## 快速试用

当前为预览版。先用临时数据跑一次完整恢复，再接入真实目录。

在 **Linux x86-64** 上准备 SQLite 3 运行库、`/usr/bin/rsync` 和 Python 3。从源码编译还需要 Git、Go 1.24 或以上版本及 C 编译器。使用支持硬链接及用户扩展属性的本地文件系统。网页资源已嵌入程序，运行控制台无需 Node.js。

**已解压 Linux 试用包？** 在解压目录运行 `python3 -B check_install.py`，然后跳到[启动控制台](#启动控制台)。从源码构建请执行下面的命令。

```bash
git clone https://github.com/wybroot/Alinkrsyncbackup.git
cd Alinkrsyncbackup
mkdir -p bin
CGO_ENABLED=1 go build -trimpath -o bin/alinkbackup ./cmd/alinkbackup
./bin/alinkbackup version
python3 -B deploy/check_install.py
```

最后一条命令会在临时目录创建文件，备份内容 `A`，将源文件改为 `B`，再校验并恢复旧版本。看到 **“隔离恢复得到 A，源文件仍为 B”** 就完成了第一次恢复。演练结束后自动清理临时数据。

想试试主存储离线时能否恢复，可以再运行 `python3 -B deploy/check_pools.py`（试用包中运行 `python3 -B check_pools.py`）。它用两个本地目录模拟主池和副本池。

## 启动控制台

在仓库根目录用普通账号运行以下命令。示例会创建一个独立实例，保留在你的主目录中。使用解压后的试用包时，在解压目录将命令里的 `deploy/setup.py` 换成 `setup.py`。

```bash
demo=$(mktemp -d "$HOME/alink-demo.XXXXXXXX")
mkdir -m 700 "$demo/source"
printf 'A\n' > "$demo/source/合同.txt"
python3 -B deploy/setup.py --home "$demo/instance" --source "$demo/source" --admin admin --port 8080
```

核对安装位置后输入 `INSTALL`，按提示设置管理员密码。在同一终端启动服务。

```bash
"$demo/instance/console" serve
```

1. 打开 [本机控制台](http://127.0.0.1:8080)，用 `admin` 登录。初始任务的定时调度默认关闭。
2. 在 **备份任务** 中找到「本机文件备份」，点击 **立即备份**。从 **运行记录** 确认任务成功。
3. 打开 **备份版本 → 浏览 / 恢复**，勾选 `合同.txt`，选择隔离目标 `sandbox`，点击 **预览恢复 → 开始恢复**。
4. 在安装目录的 `recovered/` 下找到恢复的文件，核对内容。按 `Ctrl+C` 停止前台服务，实例和备份会保留。

## 给任务选择主池和采集规则

沿用上面的示例，停止服务后，可用安装账号登记第二个本地主池。父目录须存在，目标目录由程序创建，不能与数据源、控制目录或其他池重叠。

```bash
"$demo/instance/console" primary-add -name cold -pool "$demo/cold"
"$demo/instance/console" serve
```

登记时会检查已有备份任务记录的本地来源，包括导出批次、虚拟机及 Windows 采集目录。新安装的 `console` 会自动传入配置，检查尚未运行的来源、业务连接、恢复目标及工作目录。使用旧启动脚本或自行部署时，直接执行 `alinkbackup primary-add`，另传 `-state`、`-sources`、`-profiles` 和 `-destinations` 指向服务实际使用的目录及配置。如有独立配置的副本池，再传入 `-targets /实际路径/targets.json`。

管理员可在 **存储池 → 检测主池** 核对标识、试写、读回、硬链接和清理结果。检测只在所选池的工作目录写入 4 KiB 临时文件。停服后也可运行 `"$demo/instance/alinkbackup" primary-probe -state "$demo/instance/state" -name cold`。

管理员在 **备份任务 → 采集设置** 选择 `cold`。切换后首次备份重新传输文件，旧版本仍从原池恢复。启动服务和新建备份时，全部主池须在线且标识正确。服务运行期间如有单池离线，仍可浏览、下载、校验、恢复或复制其他健康主池的已发布版本。主池演练需保持版本所在池和存放临时样本的默认主池在线。离线池中的版本不会自动改从其他主池读取。登记后请更新独立保存的控制配置和控制备份。启用这些设置后请勿用旧版程序打开实例。

- 普通文件目录支持每行一条 rsync 排除规则，例如 `/cache/` 或 `*.tmp`。本机目录可先预览采集和排除样本。数据库、Windows 和虚拟机批次须完整采集。
- 任务限速按 KiB/s 设置，同时受全局上限约束。超时按小时设置，任务值优先。两项填 0 均沿用全局设置。运行中调整全局配置，正在传输的备份仍用启动时的值，排队的任务在开始执行时读取新配置。
- 独立运行 `alinkbackup backup` 时，`-rsync-kib` 默认为不限速，`-backup-hours` 默认 6 小时，可指定 1 至 168 小时。命令行不读取控制台的运行配置。可用 `-primary cold`、`-exclude '*.tmp'`、`-rsync-kib 4096` 和 `-backup-hours 4` 指定本次参数。`-exclude` 可重复传入。

## 配置数据源和副本

主池使用本地文件系统。副本池独立配置，可选本地磁盘、挂载的 NAS、SFTP 或 S3 兼容对象存储。同一台机器上的两个目录适合演练，生产副本应放到独立设备或异地。

SFTP 副本使用严格主机密钥检查。上传中断时，服务会在连接可用且任务未取消的情况下，尝试清理本次上传的 `.pending-` 临时文件。若网络中断持续到清理阶段，远端可能仍有残留。排查时请先确认没有任务正在使用这些文件。

S3 副本需在服务端为 `/usr/bin/python3` 安装 boto3。复制时会从目标读回分卷并核对摘要，通过后才发布副本。遇到限流、授权失败、传输中断或对象锁校验失败时，可在复制记录中查看原因。排除故障后重试同一版本，未启用对象锁时可复用摘要一致的分卷。

| 配置示例 | 用途 |
| --- | --- |
| [文件来源](deploy/sources.example.json) · [连接配置](deploy/profiles.example.json) | 本机目录、SSH、已挂载的 SMB 共享及可用连接 |
| [副本池](deploy/targets.example.json) · [恢复目标](deploy/destinations.example.json) | 选择副本存储，限制恢复位置和可用账号 |
| [数据库](deploy/database.example.json) | 使用 MySQL 或 PostgreSQL 客户端做逻辑导出。需要另行验证导入和应用可用性。 |
| [Windows](deploy/windows.example.json) · [虚拟机](deploy/vm.example.json) | Windows 静态文件批次、KVM/libvirt 关机导出 |
| [告警通知](deploy/notifications.example.json) | 配置外部通知渠道 |

**接入真实数据前**，请将来源、备份池和恢复目录分开，避免路径嵌套。妥善保管实例的 `state/`、签名密钥和配置文件。先在目标环境完成恢复演练，再启用计划和自动清理。Windows、数据库、虚拟机及外部存储需要在各自环境中验证。

管理员可在 **运维中心** 查看各主池近 7 天的空间使用率，在 **统计报表** 查看达到 95% 使用率的预计时间。每小时记录一次，采样不足、文件系统标识或容量变化后会重新积累数据。多个池位于同一文件系统时共享空间，剩余容量不能相加。

在 **运行记录** 按任务、状态、入队日期或关键字查询，点击 **详情** 可查看排队与执行耗时、首次运行和自动重试记录。每页显示 50 条，可按运行 ID 查找较早的记录。

在 **运行记录** 查看实际生效的限速、超时、主池、rsync 估算和传输退出码。成功发布后还会显示条目数和逻辑大小。退出码 0 只说明对应步骤正常结束，整个任务的结果以最终状态为准。未执行的阶段、未取得退出码的进程及旧记录不补填退出码。

## 换机后定位多个主池

使用独立保管的可信配置文件恢复时，`-pool` 指向默认主池。附加主池的挂载位置有变化时，可重复传入 `-primary-root 池名=绝对路径`。示例使用尚不存在的控制目录进行预检。

```bash
./alinkbackup recover -check -state /srv/alink/rebuilt \
  -trust /media/offline/config.json -pool /mnt/main \
  -primary-root cold=/mnt/cold
```

核对已验证版本数和隔离记录。确认无误后移除 `-check` 再运行，创建只读恢复实例。映射只改变路径，所有主池仍须通过原仓库和池标识检查。使用加密控制备份时，将 `-trust` 及其参数替换为 `-from /media/offline/control.alink -control-key /media/keys/control.key`。

## 管理来源主机

管理员可在 **来源主机** 登记时填写分组，也可选择 **调整分组**，留空即可移出分组。每个来源最多属于一个分组。分组用于列表筛选，账号的可见范围仍由授权决定。**测试连接** 会检查已配置来源，报告主机公钥、身份验证、网络、源目录或工具相关的问题。

## 为同一账号分配多个角色

在 **账号与会话 → 调整权限** 设置默认角色和附加角色。备份运维和恢复员可分别限定来源或单个任务。管理员、审计员的范围为全部来源。登录时可指定本次角色，留空使用默认角色，每个会话只启用一个角色。切换时请先退出再登录。修改权限会结束该账号的全部现有会话。

只负责一个任务的运维员可以调整它的计划、执行备份、查看日志、校验副本和发起演练。该范围不允许新建任务或下载备份。若任务依赖其他未授权任务，运维员无法手动启动任务链、修改计划或恢复定时执行。此时请由具备整条任务链权限的人员操作。

恢复员还可在账号页面选择更小的范围。选择单个任务会包括将来新增的主池和副本。选择任务下的某个主池时，只能访问实际存放在该池的版本。选择一条复制任务时，只能从这条任务的异地副本恢复，重新创建复制任务后须重新授权。以上范围均可用于默认角色或附加角色。

恢复目标仍需单独授权。使用命令行 `user` 重新设置账号时，会将该账号重置为指定的单一角色。

命令行可用 `restore-scopes` 查看任务、主池和复制任务对应的 `Scope`。将需要的值完整传给 `user -scope`。下例从受保护的文件读取密码。

```bash
./alinkbackup restore-scopes -state /srv/alink/state
./alinkbackup user -state /srv/alink/state -name oncall -role operator \
  -scope 'job:任务ID' < /secure/oncall-password
./alinkbackup user -state /srv/alink/state -name reader -role restorer \
  -scope 'primary:任务ID:cold' < /secure/reader-password
```

在 `destinations.json` 中，`Allow` 控制目标使用权，`Replace` 额外控制覆盖权。填写账号名沿用原授权。多角色账号可写成 `team:restorer` 或 `team:admin`，只允许该账号用指定角色操作。例如 `"Allow": ["team:restorer"]` 表示 team 必须以恢复员身份登录才能使用该目标。请勿同时为同一账号保留不带角色的授权，否则其余有恢复能力的角色仍可使用。隔离目标禁止覆盖。

新提交的恢复、异地读回和复查记录按账号及操作角色分开显示。修改目标授权并重新加载服务后，失去权限的角色无法再查看该目标的记录。仅移除目标配置会保留原角色的历史报告，便于排查故障。旧版异地记录若未保存角色，只有账号授权版本未变化的主角色可查看。

恢复预览绑定发起角色和账号授权版本。升级后请重新生成旧版预览，调整授权后也要重新预览。

## 查询与归档操作审计

在 **操作审计** 按完整账号、操作关键字、对象标识、结果和日期筛选。管理员与审计员可以查看全部账号，其余角色仅能查看本人记录。任务提交记录显示为“已记录”，请通过运行标识查找最终结果。

点击查询后可以导出相同条件下的 CSV 或 JSON。导出会重新查询，最多 5000 条，超出时请缩小日期范围。页面按浏览器时区显示，CSV 使用 UTC，JSON 时间为 Unix 秒。

超过 5000 条时，选择 **归档 ZIP**。归档按上次查询条件读取开始时已有的记录，保留库中原记录。每 1000 条保存为一个 JSONL 文件，`manifest.json` 列出筛选条件、条数和各文件的 SHA-256。下载完成后，按文件名中的归档 ID 查询「归档操作审计」成功记录，复制其中的整包 SHA-256，用 [离线校验工具](deploy/verify_audit.py) 核对下载文件。解压安装包后在包目录运行以下命令，将示例文件名和摘要替换为实际值。

```bash
python3 verify_audit.py audit-归档ID.zip --sha256 审计记录中的64位摘要
```

校验通过后请妥善保管归档及独立保存的摘要。ZIP 未加密，包含账号、操作和对象标识。

## 反馈与许可

欢迎在 [GitHub Issues](https://github.com/wybroot/Alinkrsyncbackup/issues) 提交问题。请附上程序版本、系统环境、复现步骤和脱敏后的错误信息。

项目采用 [Apache License 2.0](LICENSE)。Go 运行时和所用的 Go 扩展库许可见 [LICENSE-Go](LICENSE-Go)。
