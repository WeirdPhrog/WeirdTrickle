package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"magitrickle"
	"magitrickle/constant"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func main() {
	if len(os.Args) > 1 {
		if os.Args[1] != "--check-config" || len(os.Args) > 3 {
			fmt.Fprintln(os.Stderr, "Usage: magitrickled [--check-config [FILE]]")
			os.Exit(2)
		}
		var filename string
		if len(os.Args) == 3 {
			filename = os.Args[2]
		}
		if err := magitrickle.CheckConfig(filename); err != nil {
			fmt.Fprintln(os.Stderr, "Configuration check failed:", err)
			os.Exit(1)
		}
		fmt.Println("Configuration OK")
		return
	}

	// Leave the session of the terminal that ran the init script. Otherwise its
	// Ctrl-C or hangup reaches the daemon and the iptables commands it runs. The
	// call fails only for a foreground start, where Ctrl-C must keep working.
	_, _ = syscall.Setsid()

	// Настройка zerolog
	consoleLogger := zerolog.ConsoleWriter{Out: os.Stdout}

	log.Logger = log.Output(zerolog.MultiLevelWriter(consoleLogger, newSyslogWriter(syslogPath)))
	log.Info().
		Str("version", constant.Version).
		Msg("starting MagiTrickle daemon")

	pidFile, err := acquirePIDFile(constant.PIDPath)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to acquire PID file")
	}
	defer pidFile.release()

	app := magitrickle.New()

	log.Info().Msg("starting service")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Запуск ядра приложения в горутине
	appResult := make(chan error, 1)
	go func() {
		appResult <- app.Start(ctx)
	}()

	// Обработка системных сигналов для graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	// A reload can wait for downloads, so it must not hold back or displace a
	// request to stop.
	reloadChan := make(chan os.Signal, 1)
	signal.Notify(reloadChan, syscall.SIGHUP)
	go func() {
		for sig := range reloadChan {
			log.Info().Msgf("received signal: %v", sig)
			if err := app.ReloadConfig(); err != nil {
				log.Error().Err(err).Msg("failed to reload config")
			}
		}
	}()

	var once sync.Once
	shutdown := func() {
		log.Info().Msg("shutting down service")
		cancel()
	}

	for {
		select {
		case err := <-appResult:
			if ctx.Err() != nil && errors.Is(err, context.Canceled) {
				err = nil
			}
			if err != nil {
				log.Error().Err(err).Msg("failed to start application")
			}
			once.Do(shutdown)
			log.Info().Msg("service stopped")
			if err != nil {
				// os.Exit skips the deferred cleanup. Init scripts and monitoring must see the failure.
				pidFile.release()
				os.Exit(1)
			}
			return
		case sig := <-sigChan:
			log.Info().Msgf("received signal: %v", sig)
			once.Do(shutdown)
		}
	}
}
