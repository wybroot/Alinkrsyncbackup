// Command alinkbackup manages a private Linux backup pools.
package main

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/console"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const usage = "用法 alinkbackup <setup|init|primary-add|primary-probe|health|user|restore-scopes|serve|backup|win-ticket|vm-export|vm-prepare|db-probe|db-backup|list|verify|restore|reconcile|save-control|recover|pool-init|pool-probe|replicate|archive-list|archive-verify|archive-restore|restore-agent|version> [选项]"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Explicit backup deadlines are applied by Store.BackupOptions. Only
// supply the CLI default when the plan has no deadline of its own.
func commandContext(parent context.Context, op string, plan backup.PlanOptions) (context.Context, context.CancelFunc) {
	if op == "backup" && plan.BackupHours > 0 && plan.BackupHours <= 168 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, 6*time.Hour)
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	op := args[0]
	f := flag.NewFlagSet(op, flag.ContinueOnError)
	state := f.String("state", "", "控制目录")
	var pool, job, id, selection, dest string
	var plan backup.PlanOptions
	var src backup.Source
	var setup console.Setup
	var passwordStdin bool
	var owners, check bool
	var name, role, scope, addr, sources, cert, key string
	var controlDir, controlKey, archive, trust string
	var signingPath string
	primaryRoots := map[string]string{}
	var full bool
	offline := op == "archive-list" || op == "archive-verify" || op == "archive-restore"
	if offline || op == "recover" {
		f.StringVar(&controlKey, "control-key", "", "32 字节控制备份密钥文件")
		f.StringVar(&archive, "from", "", "加密控制备份")
		f.StringVar(&trust, "trust", "", "独立保管的可信 config.json")
	}
	var targets, target, destinations, channels, profiles string
	switch op {
	case "serve", "pool-init", "pool-probe", "replicate", "archive-list", "archive-verify", "archive-restore":
		f.StringVar(&targets, "targets", "", "复制目标配置 JSON")
		if op != "serve" {
			f.StringVar(&target, "target", "", "目标名称")
		}
	}
	switch op {
	case "pool-init", "pool-probe":
	case "archive-list":
		f.BoolVar(&full, "full", false, "逐个版本全量读回验证文件内容")
	case "replicate", "archive-verify", "archive-restore":
		f.StringVar(&id, "id", "", "源版本 ID")
		if op == "archive-restore" {
			f.StringVar(&dest, "to", "", "新的恢复目录")
			f.BoolVar(&owners, "owners", false, "按数字 UID/GID 还原")
		}
	case "save-control":
		f.StringVar(&dest, "to", "", "新建的加密备份文件绝对路径")
		f.StringVar(&controlKey, "control-key", "", "32 字节控制备份密钥文件")
		f.StringVar(&sources, "sources", "", "可选来源配置")
	case "recover":
		f.Func("primary-root", "重定位附加主池，格式为 池名=绝对路径，可重复", func(value string) error {
			id, path, ok := strings.Cut(value, "=")
			if !ok || id == "" || id == "default" || path == "" || primaryRoots[id] != "" {
				return errors.New("请指定不重复的附加主池名称和目录，默认池用 -pool")
			}
			primaryRoots[id] = path
			return nil
		})
		f.StringVar(&pool, "pool", "", "现有存储池，默认按可信配置定位")
		f.BoolVar(&check, "check", false, "在临时目录验证重建，不发布控制目录")
		f.StringVar(&signingPath, "signing-key", "", "可选，核对并接管原仓库的签名密钥文件")
	case "user":
		f.StringVar(&name, "name", "", "账号名，密码从标准输入读取")
		f.StringVar(&role, "role", "", "admin / operator / auditor / restorer / disabled")
		f.StringVar(&scope, "scope", "", "来源标识、* 或 restore-scopes 列出的任务范围（主池和复制任务仅供恢复员）")
	case "version":
		fmt.Println("AlinkRsyncBackup " + console.Version + " · catalog v4")
		return nil
	case "win-ticket":
		f.StringVar(&job, "job", "", "任务名")
		f.StringVar(&src.Windows, "windows", "", "Windows 计算机名")
		f.StringVar(&dest, "to", "", "新建的凭证文件绝对路径")
	case "vm-export", "vm-prepare":
		f.StringVar(&dest, "to", "", "新的输出目录绝对路径")
		if op == "vm-export" {
			f.StringVar(&src.VM, "vm", "", "已关机虚拟机的 UUID")
			f.StringVar(&sources, "roots", "", "允许读取的目录绝对路径，以冒号分隔")
		} else {
			f.StringVar(&archive, "batch", "", "完整恢复批次目录绝对路径")
			f.StringVar(&trust, "sha256", "", "可信版本的 Export.ManifestSHA256")
		}
	case "db-probe", "db-backup":
		f.StringVar(&sources, "sources", "", "服务器端来源 JSON")
		f.StringVar(&name, "source-id", "", "数据库来源标识")
		if op == "db-backup" {
			f.StringVar(&job, "job", "", "任务名")
		}
	case "restore-agent":
		f.StringVar(&destinations, "policy", "", "目标机受限恢复策略")
	case "serve":
		f.StringVar(&profiles, "profiles", "", "业务连接模板 JSON")
		f.StringVar(&channels, "notifications", "", "邮件及 Webhook 渠道配置 JSON")
		f.BoolVar(&check, "check", false, "检查本机配置后退出，不监听端口或启动调度")
		f.StringVar(&destinations, "destinations", "", "恢复目标配置 JSON")
		f.StringVar(&controlDir, "control-dir", "", "每天自动保存加密控制备份的独立目录")
		f.StringVar(&controlKey, "control-key", "", "32 字节控制备份密钥文件")
		f.StringVar(&addr, "listen", "127.0.0.1:8080", "监听地址")
		f.StringVar(&sources, "sources", "", "来源配置 JSON 文件")
		f.StringVar(&cert, "cert", "", "TLS 证书文件")
		f.StringVar(&key, "key", "", "TLS 私钥文件")
	case "-h", "--help", "help":
		fmt.Println(usage)
		return nil
	case "primary-probe":
		f.StringVar(&name, "name", "default", "主池名称")
	case "primary-add":
		f.StringVar(&sources, "sources", "", "本机及远端来源配置")
		f.StringVar(&targets, "targets", "", "复制目标配置")
		f.StringVar(&profiles, "profiles", "", "业务连接模板")
		f.StringVar(&destinations, "destinations", "", "恢复目标配置")
		f.StringVar(&pool, "pool", "", "新的独立主池目录")
		f.StringVar(&name, "name", "", "主池名称")
	case "init":
		f.StringVar(&pool, "pool", "", "存储目录")
	case "setup":
		f.StringVar(&setup.Home, "home", "", "尚不存在的安装目录绝对路径")
		f.StringVar(&setup.Source, "source", "", "本机来源目录绝对路径")
		f.StringVar(&setup.Admin, "admin", "admin", "初始管理员账号")
		f.IntVar(&setup.Port, "port", 8080, "本机监听端口")
		f.BoolVar(&passwordStdin, "password-stdin", false, "从管道或文件读取初始管理员密码")
		f.BoolVar(&check, "check", false, "仅预检，不创建目录")
	case "backup", "list":
		f.StringVar(&job, "job", "", "任务名")
		if op == "backup" {
			f.IntVar(&plan.RsyncKiB, "rsync-kib", 0, "rsync 限速 KiB/s")
			f.IntVar(&plan.BackupHours, "backup-hours", 0, "备份超时 1 至 168 小时，0 使用默认值 6 小时")
			f.StringVar(&plan.Primary, "primary", "", "本地主池名称，留空使用默认池")
			f.Func("exclude", "排除模式，可重复", func(v string) error { plan.Exclude = append(plan.Exclude, v); return nil })
			f.BoolVar(&src.Export, "export", false, "校验现有数据库导出批次")
			f.StringVar(&src.Windows, "windows", "", "Windows 计算机名")
			f.StringVar(&src.VM, "vm", "", "虚拟机导出包的来源标识")
			f.StringVar(&src.SMB, "smb", "", "只读共享 //主机/共享名，需与 -windows 配合")
			f.StringVar(&src.Local, "source", "", "本地源目录")
			f.StringVar(&src.Host, "host", "", "受限 SSH 主机")
			f.IntVar(&src.Port, "port", 22, "SSH 端口")
			f.StringVar(&src.User, "user", "", "SSH 用户")
			f.StringVar(&src.Identity, "identity", "", "SSH 私钥路径")
			f.StringVar(&src.KnownHosts, "known-hosts", "", "可信主机公钥文件路径")
		}
	case "verify", "restore":
		f.StringVar(&id, "id", "", "版本 ID")
		if op == "restore" {
			f.StringVar(&selection, "path", "", "要恢复的相对路径，默认取整个版本")
			f.StringVar(&dest, "to", "", "新的隔离恢复目录")
			f.BoolVar(&owners, "owners", false, "在身份映射已核对时按原数字 UID/GID 还原")
		}
	case "reconcile", "health", "restore-scopes":
	default:
		return errors.New(usage)
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if op == "primary-add" {
		if f.NArg() != 0 {
			return errors.New("请检查主池登记参数")
		}
		if sources == "" && targets == "" && profiles == "" && destinations == "" {
			return backup.AddPrimary(*state, name, pool)
		}
		return console.RegisterPrimary(*state, name, pool, sources, targets, profiles, destinations)
	}
	if op == "setup" {
		if f.NArg() != 0 || *state != "" || check == passwordStdin {
			return errors.New("请选择 -check 预检，或用 -password-stdin 安装")
		}
		result, err := setup.PlanInstall()
		if err != nil {
			return err
		}
		if !check {
			info, err := os.Stdin.Stat()
			if err != nil || info.Mode()&os.ModeCharDevice != 0 {
				return errors.New("请通过管道或受保护文件提供密码，交互安装请用 setup.py")
			}
			raw, err := io.ReadAll(io.LimitReader(os.Stdin, 259))
			if err != nil {
				return err
			}
			password := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
			result, err = setup.Install(ctx, password)
			if err != nil {
				return err
			}
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	if op == "restore-agent" && f.NArg() == 0 {
		return backup.RunAgent(ctx, destinations, os.Stdin, os.Stdout)
	}
	if (op == "vm-export" || op == "vm-prepare") && f.NArg() == 0 && *state == "" {
		var report map[string]string
		var err error
		if op == "vm-export" {
			report, err = backup.ExportVM(ctx, src.VM, sources, dest)
		} else {
			report, err = backup.PrepareVM(ctx, archive, dest, trust)
		}
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	if offline || op == "recover" {
		if trust != "" && archive == "" && controlKey == "" {
			archive = trust
		} else if archive == "" || controlKey == "" || trust != "" {
			return errors.New("指定 -from 和 -control-key 或单独指定 -trust")
		}
	}
	if f.NArg() != 0 || (*state == "" && !offline) {
		return errors.New(usage)
	}
	out := json.NewEncoder(os.Stdout)
	if op == "restore-scopes" {
		options, err := console.RestoreScopes(ctx, *state)
		if err != nil {
			return err
		}
		return out.Encode(options)
	}
	if op == "health" {
		h, err := backup.HealthCheck(*state)
		if h.Repo != "" {
			if encErr := out.Encode(h); encErr != nil {
				return encErr
			}
		}
		return err
	}
	if op == "win-ticket" {
		grant, err := backup.IssueWindowsTicket(*state, job, src.Windows, dest)
		if err != nil {
			return err
		}
		return out.Encode(grant)
	}
	var t backup.Target
	if offline || op == "replicate" || op == "pool-init" || op == "pool-probe" {
		ts, err := backup.LoadTargets(targets)
		if err != nil {
			return err
		}
		var ok bool
		t, ok = ts[target]
		if !ok {
			return errors.New("请指定已配置的 -target")
		}
		if offline {
			if op == "archive-list" {
				cfg, e := backup.RecoveryConfig(archive, controlKey)
				if e != nil {
					return e
				}
				inventory, e := t.Inventory(ctx, cfg, full)
				if e == nil || errors.Is(e, backup.ErrInventoryPartial) {
					if err := out.Encode(inventory); err != nil {
						return err
					}
				}
				return e
			}
			if op == "archive-restore" && dest == "" {
				return errors.New("请指定 -to")
			}
			report, err := t.ReadArchiveFrom(ctx, archive, controlKey, id, dest, owners)
			if err != nil {
				return err
			}
			if err = out.Encode(report); err != nil {
				return err
			}
			if result, ok := report.(backup.RestoreResult); ok && result.State == "partial" {
				return errors.New("部分恢复，请检查 Warnings")
			}
			return nil
		}
	}
	if op == "recover" {
		report, err := backup.RecoverWithPrimaries(ctx, *state, pool, archive, controlKey, signingPath, check, primaryRoots)
		if err != nil {
			return err
		}
		return out.Encode(report)
	}
	if op == "init" {
		if err := backup.Init(*state, pool); err != nil {
			return err
		}
		return out.Encode(map[string]string{"State": "initialized"})
	}
	if op == "user" {
		var password string
		if role != "disabled" {
			data, err := io.ReadAll(io.LimitReader(os.Stdin, 259))
			if err != nil {
				return err
			}
			password = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
		}
		return console.Account(*state, name, role, scope, password)
	}
	s, err := backup.Open(*state)
	if err != nil {
		return err
	}
	defer s.Close()
	if op == "primary-probe" {
		report, e := s.ProbePrimary(name)
		if err = out.Encode(report); err != nil {
			return err
		}
		return e
	}
	if op == "db-probe" || op == "db-backup" {
		src, err = console.DatabaseSource(sources, name)
		if err != nil {
			return err
		}
		if op == "db-probe" {
			deadline, stop := context.WithTimeout(ctx, 30*time.Second)
			defer stop()
			if err = s.Probe(deadline, src); err != nil {
				return err
			}
			return out.Encode(map[string]string{"State": "checked", "Engine": src.Database.Engine})
		}
		op = "backup"
	}
	if op == "pool-init" || op == "pool-probe" {
		if err = s.CheckTarget(t); err != nil {
			return err
		}
		report, err := t.Probe(ctx, op == "pool-init", s.Pool)
		if err != nil {
			return err
		}
		return out.Encode(report)
	}
	if op == "replicate" {
		v, err := s.Replicate(ctx, t, id, func(p backup.CopyProgress) {
			fmt.Fprintln(os.Stderr, p.Phase, p.Done, "/", p.Total, p.Entries, "/", p.Count)
		})
		if err != nil {
			return err
		}
		return out.Encode(v)
	}
	if op == "save-control" {
		return s.SaveControl(dest, controlKey, sources)
	}
	if op == "serve" {
		if check {
			if err := console.CheckChannels(channels); err != nil {
				return err
			}
			if err := console.CheckServeConfig(s, *state, sources, targets, destinations, controlDir, controlKey, profiles); err != nil {
				return err
			}
			capacity := s.Capacity()
			if err := capacity.Check(0, 0); err != nil {
				return err
			}
			return out.Encode(map[string]any{"State": "checked", "Repo": s.Repo, "Capacity": capacity})
		}
		c, err := console.Open(ctx, *state, sources, s)
		if err != nil {
			return err
		}
		defer c.Close()
		if err = c.ConfigureChannels(channels); err != nil {
			return err
		}
		if err = c.ConfigureControl(controlDir, controlKey, sources); err != nil {
			return err
		}
		if err = c.ConfigureStorage(targets, profiles); err != nil {
			return err
		}
		if err = c.ConfigureDestinations(destinations); err != nil {
			return err
		}
		return c.Serve(ctx, addr, cert, key)
	}
	s.Progress = func(line string) { fmt.Fprintln(os.Stderr, line) }
	ctx, cancel := commandContext(ctx, op, plan)
	defer cancel()
	if op != "backup" {
		if err = s.Reconcile(ctx); err != nil {
			if op == "reconcile" {
				return errors.Join(err, s.Scrub(ctx))
			}
			fmt.Fprintln(os.Stderr, "有待核对的运行，继续读取已登记版本", err)
		}
	}
	switch op {
	case "backup":
		v, err := s.BackupOptions(ctx, job, src, plan)
		if err != nil {
			return err
		}
		return out.Encode(v)
	case "verify":
		v, _, err := s.Verify(ctx, id)
		if err != nil {
			return err
		}
		return out.Encode(v)
	case "restore":
		report, err := s.Restore(ctx, id, selection, dest, owners)
		if err != nil {
			return err
		}
		if err = out.Encode(report); err != nil {
			return err
		}
		if report.State == "partial" {
			return errors.New("部分完成，请检查 Warnings")
		}
	case "list":
		items, err := s.List(job)
		if err != nil {
			return err
		}
		return out.Encode(items)
	case "reconcile":
		if err = s.Scrub(ctx); err != nil {
			return err
		}
		return out.Encode(map[string]string{"State": "reconciled"})
	}
	return nil
}
