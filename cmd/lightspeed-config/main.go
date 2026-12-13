// Command lightspeed-config serves the localhost config editor and opens it in
// the browser. Restart the bot to apply saved changes.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"

	"go.uber.org/zap"

	"github.com/NotTsunami/lightspeed/internal/buildinfo"
	"github.com/NotTsunami/lightspeed/internal/logging"
	"github.com/NotTsunami/lightspeed/internal/webui"
)

func log() *zap.SugaredLogger { return zap.S().Named("webui") }

func main() {
	configPath := flag.String("config", "config.toml", "path to the bot's TOML config file")
	addr := flag.String("addr", "127.0.0.1:8077", "address to serve the editor on (loopback only)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("lightspeed-config", buildinfo.Version())
		return
	}

	logger, err := logging.Setup("console", false)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lightspeed-config:", err)
		os.Exit(2)
	}
	defer func() { _ = logger.Sync() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err = webui.NewServer(*configPath).Run(ctx, *addr, func(url string) {
		log().Infow("config editor ready", "url", url, "config", *configPath)
		openBrowser(url)
	})
	if err != nil {
		log().Errorw("config editor stopped", "err", err)
		stop()
		_ = logger.Sync()
		os.Exit(1)
	}
}

// openBrowser tries to open url in the default browser.
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log().Warnw("could not open a browser; open the URL yourself", "url", url, "err", err)
	}
}
