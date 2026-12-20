package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/mac"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/openrung/openrung-mobile-app/android/punchbridge/uiupdate"
	"github.com/openrung/openrung/connectcore/client"
	"github.com/openrung/openrung/connectcore/proxyconfig"
	"openrung/desktop/vpnservice"
	"openrung/internal/singboxruntime"
)

//go:embed all:frontend/dist
var assets embed.FS

// The split-tunnel country presets' rule sets, which this app shares with the
// mobile apps through the submodule that also carries the UI source.
//
//go:embed mobile-app/rulesets/dist/*.srs
var ruleSetAssets embed.FS

// UI exposes only staging and acknowledgement to the webview.
type UI struct {
	updater *uiupdate.Updater
	svc     *vpnservice.Service
}

// Stage fetches a UI archive only while the tunnel is connected.
func (ui *UI) Stage(raw string) error {
	if ui.svc.GetState().Status != vpnservice.StatusConnected {
		return nil
	}
	return ui.updater.Stage(raw)
}

func (ui *UI) MarkHealthy() { ui.updater.MarkHealthy() }

// tunnelProxy sends the archive download through the tunnel. Proxy mode
// captures only what uses the loopback proxy, and this process removed that
// proxy from its own environment at startup, so the download names it. TUN
// mode captures the whole device and needs no proxy.
func (ui *UI) tunnelProxy(*http.Request) (*url.URL, error) {
	// Asked again for every request of the download, redirects included.
	if ui.svc.GetState().Status != vpnservice.StatusConnected {
		return nil, errors.New("the tunnel is not connected")
	}
	if ui.svc.GetTunnelMode().Mode == "tun" {
		return nil, nil
	}
	info, err := ui.svc.GetProxyInfo()
	if err != nil {
		return nil, err
	}
	return &url.URL{Scheme: "http", Host: info.Endpoint}, nil
}

func main() {
	// If this process was launched from a shell using OpenRung's helper, remove
	// only our own inherited loopback proxy values before any HTTP transport can
	// cache them. The parent shell remains activated and unrelated upstream
	// proxy settings remain intact.
	proxyconfig.SanitizeInheritedProxyEnvironment()

	// Before any GUI startup work: the connection engine runs the bundled
	// sing-box engine by re-invoking this binary (singbox.go), and that child
	// must stay headless.
	if handled, err := dispatchSubcommand(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}

	// WebKitGTK's DMABUF renderer blanks the whole window on some NVIDIA
	// driver combinations; it must be disabled before the webview process is
	// created, which is why this lives here and not in vpnservice.
	if runtime.GOOS == "linux" && os.Getenv("WEBKIT_DISABLE_DMABUF_RENDERER") == "" {
		os.Setenv("WEBKIT_DISABLE_DMABUF_RENDERER", "1")
	}

	svc := vpnservice.New()
	if ruleSets, err := fs.Sub(ruleSetAssets, "mobile-app/rulesets/dist"); err == nil {
		svc.RuleSets = ruleSets
	}
	// The engine's sing-box child process is this executable (singbox.go), so
	// there is no external binary to hunt for on a PATH a Finder-launched .app
	// never had. OPENRUNG_SING_BOX overrides that with an external binary —
	// the desktop counterpart of the client's -sing-box flag, and the escape
	// hatch for builds whose linked engine is unusable (see below).
	if external := os.Getenv("OPENRUNG_SING_BOX"); external != "" {
		svc.SingBoxPath = external
	} else {
		exe, err := singboxruntime.SelfPath()
		if err != nil {
			log.Fatal(err)
		}
		svc.SingBoxPath = exe
		// The bundled run shim speaks the stdin-close stop protocol, giving
		// the engine a graceful stop that works on Windows and a tunnel child
		// that unwinds itself if this process dies without running teardown.
		svc.SingBoxStopsOnStdinClose = true
		if !singboxruntime.UTLSEnabled {
			// Only packaged builds (scripts/versioned-wails-build.mjs) carry
			// the engine's build tags; a plain `wails dev` or `go build`
			// binary links an engine that cannot dial any relay, so every
			// connect would fail with upstream's rebuild hint buried in the
			// engine state. Those builds start from a terminal — say so there,
			// with the recovery knobs.
			log.Printf("warning: %s — every connect will fail; rebuild with `wails dev -tags with_utls` or point OPENRUNG_SING_BOX at an external sing-box binary", singboxruntime.VersionLine())
		}
	}

	// An instance started elevated for TUN mode lets the one that started it
	// finish quitting; an instance whose stored mode is TUN but which lacks
	// the rights starts that elevated instance and ends here.
	vpnservice.WaitForRelaunchParent(os.Args[1:])
	if svc.RelaunchForTUN(context.Background(), os.Args[1:]) {
		return
	}

	ui := &UI{svc: svc}
	var frontend fs.FS = assets
	// Next to the rest of the per-install state (internal/clientstate).
	if base, err := os.UserConfigDir(); err == nil && client.AppVersion() != "dev" {
		ui.updater = uiupdate.New(filepath.Join(base, "openrung"), "desktop", client.AppVersion())
		ui.updater.Proxy = ui.tunnelProxy
		if updated, _ := ui.updater.Launch(); updated != nil {
			frontend = updated
		}
	}
	err := wails.Run(&options.App{
		Title:            "OpenRung",
		Width:            defaultWindowWidth,
		Height:           defaultWindowHeight,
		MinWidth:         minWindowWidth,
		MinHeight:        minWindowHeight,
		BackgroundColour: &options.RGBA{R: 4, G: 12, B: 9, A: 1},
		AssetServer:      &assetserver.Options{Assets: frontend},
		OnStartup: func(ctx context.Context) {
			fitWindowToScreen(ctx)
			// vpnservice stays free of wails imports (Emitter isolation, see
			// plan §Wails v2→v3); the runtime coupling is confined to here.
			svc.Emitter = func(state vpnservice.NativeVpnState) {
				wailsruntime.EventsEmit(ctx, "openrungStateChanged", state)
			}
			svc.Quit = func() { wailsruntime.Quit(ctx) }
			svc.Startup(ctx)
		},
		OnShutdown: func(ctx context.Context) {
			svc.Shutdown(ctx)
		},
		Bind: []interface{}{svc, ui},
		Mac: &mac.Options{
			Appearance: mac.NSAppearanceNameDarkAqua,
		},
	})
	if err != nil {
		log.Fatal(err)
	}
}
