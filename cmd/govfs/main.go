// Package main은 govfs 서버의 진입점입니다.
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/gofiber/fiber/v3"
	"github.com/joho/godotenv"
	"github.com/kardianos/service"
	"github.com/shabatoily/govfs/cmd"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/server"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/spf13/cobra"
)

type program struct {
	appInfo    config.AppInfo
	configPath string
	app        *fiber.App
	cancel     context.CancelFunc
	logger     service.Logger
}

// Start는 서비스 관리자를 차단하지 않고 HTTP 서버를 시작합니다.
func (p *program) Start(_ service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	app, address, err := p.loadApp(ctx)
	if err != nil {
		cancel()
		return err
	}

	p.app = app
	p.cancel = cancel
	go func() {
		if err := app.Listen(address); err != nil && !errors.Is(err, context.Canceled) {
			_ = p.logger.Error(err)
		}
	}()
	return nil
}

// Stop은 HTTP 서버와 연결된 저장소를 정상적으로 종료합니다.
func (p *program) Stop(_ service.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	if p.app == nil {
		return nil
	}
	return p.app.ShutdownWithTimeout(server.ShutdownTimeout)
}

func (p *program) runForeground() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app, address, err := p.loadApp(ctx)
	if err != nil {
		return err
	}
	return listenForeground(ctx, app, address)
}

// listenForeground은 리스너가 닫힌 뒤에도 종료 후크의 리소스 정리가 끝날 때까지 기다립니다.
func listenForeground(ctx context.Context, app *fiber.App, address string) error {
	shutdownDone := make(chan struct{})
	var once sync.Once
	app.Hooks().OnPostShutdown(func(_ error) error {
		once.Do(func() { close(shutdownDone) })
		return nil
	})
	err := app.Listen(address, fiber.ListenConfig{GracefulContext: ctx, ShutdownTimeout: server.ShutdownTimeout})
	if ctx.Err() != nil {
		<-shutdownDone
	}
	return err
}

// loadApp은 서비스 실행과 직접 실행에서 같은 설정·서버 초기화를 사용합니다.
func (p *program) loadApp(ctx context.Context) (*fiber.App, string, error) {
	cfg, err := config.LoadWithViper(p.configPath, p.appInfo)
	if err != nil {
		return nil, "", err
	}
	cfg.SetContext(ctx)
	app, err := server.New(cfg)
	if err != nil {
		return nil, "", err
	}
	return app, ":" + strconv.Itoa(cfg.Server.Port), nil
}

// @title govfs
// @version 1.0.0
// @description govfs is a virtual file system server
// @contact.name meteormin
// @contact.email miniyu97@gmail.com
// @servers.url http://localhost:3000
// @servers.description Localhost
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description Bearer 토큰을 "Bearer {token}" 형식으로 입력합니다.
func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() error {
	_ = godotenv.Load()
	return newRootCommand(cmd.GetAppInfo()).Execute()
}

func newRootCommand(appInfo config.AppInfo) *cobra.Command {
	var configPath string
	var prg *program
	var svc service.Service
	serveCommand := &cobra.Command{
		Use:   "serve",
		Short: "Run the govfs server in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return prg.runForeground()
		},
	}

	initCommand := &cobra.Command{
		Use:   "init",
		Short: "Initialize a new system catalog and first administrator",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithViper(prg.configPath, appInfo)
			if err != nil {
				return err
			}
			cfg.SetContext(command.Context())
			return server.Initialize(cfg)
		},
	}

	var root *cobra.Command
	backupCommand := newBackupCommand(func(command *cobra.Command) (*config.Config, error) {
		cfg, err := config.LoadWithViper(prg.configPath, appInfo)
		if err == nil {
			cfg.SetContext(command.Context())
		}
		return cfg, err
	})
	root = &cobra.Command{
		Use:               appInfo.Name,
		Short:             appInfo.Description,
		Version:           appInfo.Version,
		Args:              cobra.NoArgs,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		PersistentPreRunE: func(command *cobra.Command, _ []string) error {
			path, err := absoluteConfigPath(configPath)
			if err != nil {
				return err
			}
			prg = &program{appInfo: appInfo, configPath: path}
			if command == initCommand || command == serveCommand || command == backupCommand ||
				command.Parent() == backupCommand || (command == root && service.Interactive()) {
				return nil
			}
			if command != root {
				if err := checkServiceUser(runtime.GOOS, os.Geteuid()); err != nil {
					return err
				}
			}

			svc, err = newService(prg)
			if err != nil {
				return err
			}
			prg.logger, err = svc.Logger(nil)
			return err
		},
		RunE: func(_ *cobra.Command, _ []string) error {
			if service.Interactive() {
				return prg.runForeground()
			}
			return svc.Run()
		},
	}

	root.PersistentFlags().StringVarP(&configPath, "config", "c", "", "config file path")

	serviceCommand := &cobra.Command{
		Use:   "service",
		Short: "Manage the govfs service",
		Args:  cobra.NoArgs,
	}

	for _, action := range service.ControlAction {
		serviceCommand.AddCommand(&cobra.Command{
			Use:   action,
			Short: action + " the govfs service",
			Args:  cobra.NoArgs,
			RunE: func(_ *cobra.Command, _ []string) error {
				return service.Control(svc, action)
			},
		})
	}

	serviceCommand.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show the govfs service status",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			status, err := svc.Status()
			if err != nil {
				return err
			}
			command.Println(serviceStatusText(status))
			return nil
		},
	})

	root.AddCommand(initCommand, serveCommand, serviceCommand, backupCommand)
	root.AddCommand(&cobra.Command{
		Use:               "version",
		Short:             "Show govfs version",
		Args:              cobra.NoArgs,
		PersistentPreRunE: func(_ *cobra.Command, _ []string) error { return nil },
		Run: func(c *cobra.Command, _ []string) {
			c.Println(appInfo.Name + " " + appInfo.Version)
		},
	})

	return root
}

func newBackupCommand(loadConfig func(*cobra.Command) (*config.Config, error)) *cobra.Command {
	command := &cobra.Command{Use: "backup", Short: "Create or restore a complete offline server backup"}
	addBackupCommand(command, "create", "Create a complete server backup while the server is stopped", loadConfig,
		services.CreateSystemBackup, "Created complete server backup")
	addBackupCommand(command, "restore", "Restore a complete server backup into new configured storage paths", loadConfig,
		services.RestoreSystemBackup, "Restored complete server backup into configured storage paths")
	return command
}

type systemBackupAction func(*config.Config, string, []byte) error

func addBackupCommand(parent *cobra.Command, action, short string, loadConfig func(*cobra.Command) (*config.Config, error),
	backup systemBackupAction, completeMessage string,
) {
	var passwordFile string
	command := &cobra.Command{
		Use:   action + " <archive>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			cfg, err := loadConfig(command)
			if err != nil {
				return err
			}
			password, err := readBackupPassword(passwordFile)
			if err != nil {
				return err
			}
			if err := backup(cfg, args[0], password); err != nil {
				return err
			}
			command.Printf("%s: %s\n", completeMessage, args[0])
			return nil
		},
	}
	command.Flags().StringVar(&passwordFile, "password-file", "", "file containing the backup encryption password")
	_ = command.MarkFlagRequired("password-file")
	parent.AddCommand(command)
}

func readBackupPassword(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return []byte(strings.TrimRight(string(data), "\r\n")), nil
}

func checkServiceUser(goos string, euid int) error {
	if goos == "darwin" && euid == 0 {
		return errors.New("govfs uses a per-user macOS LaunchAgent; run govfs service as the user who installed it, without sudo")
	}
	return nil
}

func serviceStatusText(status service.Status) string {
	switch status {
	case service.StatusRunning:
		return "running"
	case service.StatusStopped:
		return "stopped"
	default:
		return "unknown"
	}
}

func newService(prg *program) (service.Service, error) {
	return service.New(prg, &service.Config{
		Name:        prg.appInfo.Name,
		DisplayName: prg.appInfo.Name,
		Description: prg.appInfo.Description,
		Arguments:   []string{"--config", prg.configPath},
		EnvVars:     serviceEnv(),
		Option: service.KeyValue{
			"UserService": true,
			"RunAtLoad":   true,
		},
	})
}

func absoluteConfigPath(path string) (string, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".govfs", "config.toml"), nil
	}
	return filepath.Abs(path)
}

func serviceEnv() map[string]string {
	env := make(map[string]string)
	envKeys := []string{
		"SERVER_AUTH_ADMIN_USERNAME",
		"SERVER_AUTH_ADMIN_PASSWORD",
		"SERVER_AUTH_JWT_SECRET",
		"USERPROFILE",
	}

	for _, name := range envKeys {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	return env
}
