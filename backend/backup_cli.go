package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sb-proxy/backend/api"
	"sb-proxy/backend/backup"
	appdb "sb-proxy/backend/database"
	"sb-proxy/backend/models"
	"sb-proxy/backend/services"
	"sb-proxy/internal/agreement"
	"sb-proxy/internal/kernel"
)

type backupCLI struct {
	command     string
	path        string
	env         string
	modules     []string
	risk        bool
	noKeys      bool
	inspect     bool
	json        bool
	stdin       *os.File
	reader      *bufio.Reader
	output      io.Writer
	diagnostics io.Writer
}

func runBackupCLI(args []string, stdin *os.File, output, diagnostics io.Writer) error {
	if len(args) == 0 || args[0] != "export" && args[0] != "import" {
		return errors.New("用法：backup export 或 backup import；使用 --help 查看参数")
	}
	cli := backupCLI{command: args[0], stdin: stdin, reader: bufio.NewReader(stdin), output: output, diagnostics: diagnostics}
	flags := flag.NewFlagSet("backup "+cli.command, flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	modulesRaw := ""
	if cli.command == "export" {
		modulesRaw = "groups,nodes,settings"
		flags.StringVar(&cli.path, "o", "", "输出目录或文件")
		flags.StringVar(&cli.path, "output", "", "输出目录或文件")
		flags.BoolVar(&cli.noKeys, "no-keys", false, "剥离敏感凭据")
	} else {
		flags.StringVar(&cli.path, "f", "", "备份文件")
		flags.StringVar(&cli.path, "file", "", "备份文件")
		flags.BoolVar(&cli.inspect, "inspect", false, "仅查看备份信息")
	}
	flags.StringVar(&modulesRaw, "modules", modulesRaw, "逗号分隔的模块列表")
	flags.StringVar(&cli.env, "passphrase-env", "", "保存备份口令的环境变量名")
	flags.BoolVar(&cli.risk, "yes-risk", false, "确认导入或导出管理员凭据和会话")
	flags.BoolVar(&cli.json, "json", false, "输出 JSON")
	remaining := args[1:]
	if cli.command == "import" && len(remaining) > 0 && !strings.HasPrefix(remaining[0], "-") {
		remaining = append(slices.Clone(remaining[1:]), remaining[0])
	}
	if err := flags.Parse(remaining); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() == 1 && cli.command == "import" && cli.path == "" {
		cli.path = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return errors.New("备份命令参数过多或文件路径重复")
	}
	if cli.command == "import" && cli.path == "" {
		return errors.New("请使用 --file 指定备份文件")
	}
	flags.Visit(func(option *flag.Flag) {
		if option.Name == "modules" {
			cli.modules = []string{}
		}
	})
	if modulesRaw != "" {
		for module := range strings.SplitSeq(modulesRaw, ",") {
			cli.modules = append(cli.modules, strings.TrimSpace(module))
		}
	}
	passphrase, err := cli.passphrase()
	if err != nil {
		return err
	}
	if strings.TrimSpace(passphrase) == "" {
		return errors.New("备份口令不能为空")
	}
	var bundle *backup.Bundle
	if cli.command == "import" {
		data, err := os.ReadFile(cli.path)
		if err != nil {
			return err
		}
		bundle, err = backup.Decrypt(data, passphrase)
		if err != nil {
			return err
		}
		if cli.inspect {
			return cli.print(bundle.Inspect())
		}
		if cli.modules == nil {
			cli.modules = slices.DeleteFunc(slices.Clone(bundle.Modules), func(module string) bool { return module == backup.Auth })
			if len(cli.modules) == 0 {
				return errors.New("此备份仅含认证模块，请显式指定 --modules auth --yes-risk")
			}
		}
	}
	if slices.Contains(cli.modules, backup.Auth) && !cli.risk {
		if cli.noKeys {
			return errors.New("认证模块需要包含敏感凭据")
		}
		if !agreement.IsTTY(stdin) {
			return errors.New("包含管理员凭据和会话，请使用 --yes-risk 确认风险")
		}
		_, _ = fmt.Fprint(diagnostics, "将读取或恢复管理员凭据及有效会话。输入 yes 确认：")
		answer, err := cli.reader.ReadString('\n')
		if err != nil || !strings.EqualFold(strings.TrimSpace(answer), "yes") {
			return errors.New("已取消备份操作")
		}
		cli.risk = true
	}
	if bundle != nil {
		if _, err := bundle.Selected(cli.modules, cli.risk); err != nil {
			return err
		}
	}
	dir := os.Getenv("CONFIG_DIR")
	if dir == "" {
		dir = defaultConfigDir
	}
	if cli.command == "import" {
		if err := ensureSecureConfigDir(dir); err != nil {
			return err
		}
	}
	open := appdb.Open
	if cli.command == "export" {
		open = appdb.OpenExisting
	}
	db, err := open(dir)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	if cli.command == "export" {
		exported, err := backup.Export(ctx, db, passphrase, backup.ExportOptions{Modules: cli.modules, IncludeKeys: !cli.noKeys, AcknowledgeRisk: cli.risk})
		if err != nil {
			return err
		}
		now, err := time.Parse(time.RFC3339, exported.Created)
		if err != nil {
			return err
		}
		path, err := backup.WriteFileAtomic(cli.path, []byte(exported.Content), now)
		if err != nil {
			return err
		}
		exported.Content, exported.Filename = "", filepath.Base(path)
		if cli.json {
			return cli.print(struct {
				*backup.Exported
				Path string `json:"path"`
			}{exported, path})
		}
		_, err = fmt.Fprintf(output, "已保存 %s\n分组 %d，节点 %d，设置 %d，管理员密码 %d，会话 %d\n", path, exported.Counts.Groups, exported.Counts.Nodes, exported.Counts.Settings, exported.Counts.AuthPassword, exported.Counts.AuthSessions)
		return err
	}
	if err := initializeBackupTarget(ctx, db); err != nil {
		return err
	}
	var service *services.SingBoxService
	if slices.Contains(cli.modules, backup.Groups) || slices.Contains(cli.modules, backup.Nodes) || slices.Contains(cli.modules, backup.Settings) {
		binary, err := kernel.Prepare(dir)
		if err != nil {
			return err
		}
		service = services.NewSingBoxService(dir, services.WithBinaryPath(binary))
	}
	result, err := api.NewHandler(db, service).RestoreBackup(ctx, bundle, cli.modules, cli.risk, false)
	if err != nil {
		return err
	}
	return cli.print(result)
}

func initializeBackupTarget(ctx context.Context, db *sql.DB) error {
	query := "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='settings'"
	switch appdb.DialectFor(db) {
	case appdb.DialectPostgres:
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name='settings'"
	case appdb.DialectMySQL:
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='settings'"
	}
	var count int
	if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return models.InitDB(db)
	}
	return nil
}

func (cli *backupCLI) print(value any) error {
	encoder := json.NewEncoder(cli.output)
	if !cli.json {
		encoder.SetIndent("", "  ")
	}
	return encoder.Encode(value)
}

func (cli *backupCLI) passphrase() (string, error) {
	if cli.env != "" {
		value, ok := os.LookupEnv(cli.env)
		if !ok {
			return "", fmt.Errorf("口令环境变量 %s 未设置", cli.env)
		}
		return value, nil
	}
	if !agreement.IsTTY(cli.stdin) {
		return "", errors.New("非交互终端需要 --passphrase-env 指定口令环境变量")
	}
	stty := func(args ...string) ([]byte, error) {
		command := exec.Command("stty", args...)
		command.Stdin = cli.stdin
		return command.Output()
	}
	state, err := stty("-g")
	if err != nil {
		return "", fmt.Errorf("无法安全读取终端口令，请使用 --passphrase-env：%w", err)
	}
	if _, err := stty("-echo"); err != nil {
		return "", err
	}
	defer func() { _, _ = stty(strings.TrimSpace(string(state))) }()
	read := func(prompt string) (string, error) {
		_, _ = fmt.Fprint(cli.diagnostics, prompt)
		line, err := cli.reader.ReadString('\n')
		_, _ = fmt.Fprintln(cli.diagnostics)
		return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), err
	}
	passphrase, err := read("备份口令：")
	if err != nil {
		return "", err
	}
	if cli.command == "export" {
		confirmation, err := read("再次输入口令：")
		if err != nil {
			return "", err
		}
		if passphrase != confirmation {
			return "", errors.New("两次输入的备份口令不一致")
		}
	}
	return passphrase, nil
}
