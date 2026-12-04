package main

import (
	"context"
	"embed"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/menu"
	"github.com/wailsapp/wails/v2/pkg/menu/keys"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:frontend/dist
var assets embed.FS

func buildAppMenu(app *App) *menu.Menu {
	appMenu := menu.NewMenu()

	fileMenu := appMenu.AddSubmenu("应用")
	fileMenu.AddText("在浏览器中打开", keys.CmdOrCtrl("o"), func(_ *menu.CallbackData) {
		app.OpenInBrowser()
	})
	fileMenu.AddText("重新加载控制台", keys.CmdOrCtrl("r"), func(_ *menu.CallbackData) {
		if app.ctx != nil {
			runtime.WindowReloadApp(app.ctx)
		}
	})
	fileMenu.AddText("重启内置 Web 服务", nil, func(_ *menu.CallbackData) {
		go app.RestartWebUI()
	})
	fileMenu.AddSeparator()
	fileMenu.AddText("切换开机自启动", nil, func(_ *menu.CallbackData) {
		go app.ToggleAutoStartup()
	})
	fileMenu.AddSeparator()
	fileMenu.AddText("退出 cftunnelX", keys.CmdOrCtrl("q"), func(_ *menu.CallbackData) {
		if app.ctx != nil {
			runtime.Quit(app.ctx)
		}
	})

	tunnelMenu := appMenu.AddSubmenu("隧道")
	tunnelMenu.AddText("启动活动隧道", nil, func(_ *menu.CallbackData) {
		go app.TunnelAction("up")
	})
	tunnelMenu.AddText("停止活动隧道", nil, func(_ *menu.CallbackData) {
		go app.TunnelAction("down")
	})

	return appMenu
}

func main() {
	app := NewApp()
	err := wails.Run(&options.App{
		Title:     "cftunnelX",
		Width:     1280,
		Height:    820,
		MinWidth:  960,
		MinHeight: 640,
		Menu:      buildAppMenu(app),
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId: "com.shiranzby.cftunnelX.desktop",
			OnSecondInstanceLaunch: func(_ options.SecondInstanceData) {
				if app.ctx != nil {
					runtime.WindowUnminimise(app.ctx)
					runtime.WindowShow(app.ctx)
				}
			},
		},
		Bind: []interface{}{app},
		OnStartup: func(ctx context.Context) {
			app.startup(ctx)
		},
		OnShutdown: func(ctx context.Context) {
			app.shutdown(ctx)
		},
	})
	if err != nil {
		println("Error:", err.Error())
	}
}
