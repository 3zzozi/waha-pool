package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/3zzozi/waha-pool/internal/api"
	"github.com/3zzozi/waha-pool/internal/browser"
	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/service"
	"github.com/3zzozi/waha-pool/internal/svcinstall"
	"github.com/3zzozi/waha-pool/internal/webdav"
)

// UIHandler is set by the dashboard package (internal/ui) at init time.
var uiHandler func(*api.Server, *service.Service) http.Handler

func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

// runServers runs the API/dashboard (and optionally WebDAV and the
// scheduler) until interrupted.
func runServers(ctx context.Context, g *globals, s *service.Service, paths config.Paths, scheduler bool, onReady func(*api.Server)) error {
	ctx, cancel := signalContext(ctx)
	defer cancel()
	cfg := s.Config()
	srv := api.New(s, g.logger())
	if uiHandler != nil {
		srv.UI = uiHandler(srv, s)
	}
	addr := cfg.UI.Listen
	if err := srv.Listen(addr); err != nil {
		// The configured port is busy: take any free loopback port.
		if err2 := srv.Listen("127.0.0.1:0"); err2 != nil {
			return err
		}
	}
	if err := srv.WriteRuntime(paths.Runtime); err != nil {
		return err
	}
	defer func() { _ = os.Remove(paths.Runtime) }()
	errc := make(chan error, 3)
	go func() { errc <- srv.Serve(ctx) }()

	var dav *webdav.Server
	if s.State() == service.Ready {
		dav = webdav.New(s, filepath.Join(paths.Cache, "webdav"))
		if err := dav.Listen("127.0.0.1:0"); err == nil {
			go func() { errc <- dav.Serve(ctx) }()
			// The password goes only into the private runtime file, never
			// to stderr (a service's stderr ends up in a log file).
			srv.WebDAV = &api.WebDAVLogin{URL: dav.URL(), User: webdav.User, Password: dav.Password()}
			if err := srv.WriteRuntime(paths.Runtime); err != nil {
				return err
			}
		} else {
			dav = nil
		}
	}
	if scheduler {
		go func() {
			// Wait for the pool to be unlocked (from the dashboard if needed).
			for s.State() != service.Ready {
				select {
				case <-ctx.Done():
					errc <- nil
					return
				case <-time.After(2 * time.Second):
				}
			}
			d, err := s.Daemon()
			if err != nil {
				errc <- err
				return
			}
			errc <- d.Run(ctx)
		}()
	}
	if onReady != nil {
		onReady(srv)
	}
	if dav != nil {
		fmt.Fprintf(os.Stderr, "WebDAV: %s  (run `waha serve webdav` to see the user and password)\n", dav.URL())
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-errc:
		cancel()
		return err
	}
}

func newDaemonCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run the background service (checks, scrubs, repairs, alerts, dashboard API)",
		Long: "Runs until stopped. Normally started by the OS service that `waha init` installs.\n" +
			"It unlocks with the key in your OS keyring, or the passphrase in $WAHA_PASSPHRASE_FILE,\n" +
			"or waits to be unlocked from the dashboard.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := g.paths()
			if err != nil {
				return err
			}
			s, err := newService(g, paths)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			if s.State() == service.Uninitialized {
				return config.ErrNotFound
			}
			if err := s.UnlockUnattended(cmd.Context()); err != nil {
				g.logger().Warn("waiting to be unlocked from the dashboard", "reason", err)
			}
			return runServers(cmd.Context(), g, s, paths, true, func(srv *api.Server) {
				fmt.Fprintf(os.Stderr, "waha daemon running; dashboard API on http://%s (open it with `waha ui`)\n", srv.Addr())
			})
		},
	}
}

func newUICmd(g *globals) *cobra.Command {
	var noOpen bool
	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Open the web dashboard (setup wizard on first run)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := g.paths()
			if err != nil {
				return err
			}
			open := func(u string) {
				fmt.Println("Dashboard: " + u + "\n(This sign-in link works once. Keep this window open; press Ctrl-C to stop.)")
				if !noOpen {
					_ = browser.Open(u)
				}
			}
			// The daemon is running: just get a sign-in link from it.
			if c, err := api.Dial(cmd.Context(), paths.Runtime); err == nil {
				link, err := c.UILink(cmd.Context())
				if err != nil {
					return err
				}
				fmt.Println("Dashboard: " + link)
				if !noOpen {
					_ = browser.Open(link)
				}
				return nil
			}
			s, err := newService(g, paths)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			if s.State() == service.Locked {
				_ = s.UnlockUnattended(cmd.Context()) // otherwise the dashboard asks
			}
			return runServers(cmd.Context(), g, s, paths, false, func(srv *api.Server) { open(srv.LoginURL()) })
		},
	}
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print the link instead of opening the browser")
	return cmd
}

func newServeCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "serve", Short: "Serve the pool to other programs"}
	var addr string
	dav := &cobra.Command{
		Use:   "webdav",
		Short: "Mount the pool as a drive (WebDAV on 127.0.0.1)",
		Long: "Serves the pool over WebDAV on this computer only. Mount it in Finder (Go → Connect to Server),\n" +
			"Windows Explorer (Map network drive) or a Linux file manager, with the printed user and password.\n" +
			"If the daemon is running, it already serves WebDAV, and this command shows how to connect to it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := g.paths()
			if err != nil {
				return err
			}
			if c, err := api.Dial(cmd.Context(), paths.Runtime); err == nil {
				login := c.WebDAV()
				if login == nil {
					return errors.New("the daemon is running but not serving WebDAV yet (is the pool unlocked?)")
				}
				printWebDAVLogin(login.URL, login.User, login.Password, false)
				return nil
			}
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			l, ok := b.(local)
			if !ok {
				return errors.New("WebDAV needs the pool in this process")
			}
			defer func() { _ = l.Close() }()
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			srv := webdav.New(l.s, filepath.Join(paths.Cache, "webdav"))
			if err := srv.Listen(addr); err != nil {
				return err
			}
			printWebDAVLogin(srv.URL(), webdav.User, srv.Password(), true)
			return srv.Serve(ctx)
		},
	}
	dav.Flags().StringVar(&addr, "addr", "127.0.0.1:8738", "address (loopback only)")
	cmd.AddCommand(dav)
	return cmd
}

func newServiceCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "service", Short: "Install or remove the background service"}
	cmd.AddCommand(&cobra.Command{
		Use: "install", Short: "Install and start the background service for your user", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			paths, err := g.paths()
			if err != nil {
				return err
			}
			s, err := newService(g, paths)
			if err != nil {
				return err
			}
			msg, err := s.InstallService()
			if err != nil {
				return err
			}
			fmt.Println(green("✓ " + msg))
			if runtime.GOOS == "linux" {
				fmt.Println("To keep it running while you're logged out: loginctl enable-linger $USER")
			}
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "uninstall", Short: "Stop and remove the background service", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			in, err := svcinstall.New(runtime.GOOS)
			if err != nil {
				return err
			}
			if err := in.Uninstall(); err != nil {
				return err
			}
			fmt.Println(green("✓ Background service removed."))
			return nil
		},
	})
	return cmd
}

// printWebDAVLogin shows the WebDAV login to the user at the terminal. It
// goes to stdout of an interactive command, never to a log.
func printWebDAVLogin(url, user, password string, foreground bool) {
	fmt.Printf("WebDAV is serving your pool at %s\n  user: %s\n  password: %s\n", url, user, password)
	if foreground {
		fmt.Println("Press Ctrl-C to stop.")
	} else {
		fmt.Println("(served by the background daemon; the password changes each time it restarts)")
	}
}
