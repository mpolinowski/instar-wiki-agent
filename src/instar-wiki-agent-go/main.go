package main

import (
	"embed"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
)

//go:embed all:frontend/dist
var assets embed.FS

// Dev-mode note: `wails dev` rejects the webview's requests unless the host is
// trusted — the dev server requires WAILS_DEV_ALLOWED_HOSTS=wails.localhost
// (see the devserver host guard in the wails v2.17 source). Production builds
// are unaffected.

func main() {
	// Create an instance of the app structure
	app := NewApp()

	// Create application with options
	err := wails.Run(&options.App{
		// Product name, matching the Rust track's productName, the Python
		// page_title, and the frontend document title (all "INSTAR Wiki Agent").
		Title:  "INSTAR Wiki Agent",
		Width:  1024,
		Height: 768,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 27, G: 38, B: 54, A: 1},
		OnStartup:        app.startup,
		OnShutdown:       app.shutdown,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
