// Command alinkwindows collects static files or restores a verified content batch.
package main

import (
	"alinkbackup/internal/winbatch"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 1 && args[0] == "version" {
		fmt.Println("AlinkWindows M7-preview ·", winbatch.Format)
		return nil
	}
	if len(args) == 0 || args[0] != "collect" && args[0] != "restore" {
		return errors.New("用法 alinkwindows <collect|restore|version> [选项]")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	var src, ticket, hash string
	to := f.String("to", "", "新建的隔离输出目录")
	if args[0] == "collect" {
		f.StringVar(&src, "source", "", "静态文件目录")
		f.StringVar(&ticket, "ticket", "", "本次作业凭证文件")
	} else {
		f.StringVar(&src, "batch", "", "完整批次目录")
		f.StringVar(&hash, "sha256", "", "已验证版本的 Export.ManifestSHA256")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 || src == "" || *to == "" {
		return errors.New("请指定输入和新的输出目录")
	}
	fmt.Fprintln(os.Stderr, "静态文件模式仅保留内容、目录和修改时间。无 VSS、NTFS ACL、备用数据流和重解析点恢复。")
	var err error
	if args[0] == "collect" {
		hash, err = winbatch.Collect(ctx, src, *to, ticket)
	} else {
		err = winbatch.Restore(ctx, src, *to, hash)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"State": "succeeded", "Operation": args[0], "ManifestSHA256": hash})
}
