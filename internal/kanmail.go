package internal

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"path"
	"runtime"
	"sync"

	"github.com/rs/zerolog"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/services/dock"

	"github.com/oxygem/kanmail/internal/caches"
	"github.com/oxygem/kanmail/internal/constants"
	"github.com/oxygem/kanmail/internal/services"
	"github.com/oxygem/kanmail/internal/upgrades"
	"github.com/oxygem/kanmail/internal/util"
)

const (
	appName        = "Kanmail v2"
	appDescription = "Yo dawg I herd u like kanban so I put kanban in your emails so you can kanban while you email"
)

type Kanmail struct {
	log zerolog.Logger

	App    *application.App
	Caches *caches.Caches

	// Wails3 services
	AppService      *services.AppService
	SettingsService *services.SettingsService
	AccountsService *services.AccountsService
	EmailsService   *services.EmailsService
	ContactsService *services.ContactsService

	WatchManager *services.FolderWatchManager
}

func NewKanmailApp(assets fs.FS, log zerolog.Logger, version int, logFilename string) *Kanmail {
	util.WaitForRestartingParent()

	cachedKeyring := util.NewCachedKeyring()
	appService := services.NewAppService(log, version, cachedKeyring)
	settingsService := services.NewSettingsService(log, logFilename, appService, cachedKeyring)

	caches := caches.NewCaches(log, path.Join(settingsService.CacheDir, "caches.db"))

	accountsService := services.NewAccountsService(log, settingsService, caches, appService)
	emailsService := services.NewEmailsService(log, accountsService, appService)
	contactsService := services.NewContactsService(log, caches)
	dockService := dock.New()

	watchManager := services.NewFolderWatchManager(log, settingsService, accountsService, appService)

	var assetsHandler http.Handler
	if assets != nil {
		assetsHandler = application.AssetFileServerFS(assets)
	}

	// macOS already keeps a single instance and hands it clicked links, elsewhere
	// a second launch (eg a mailto: link) is forwarded to the running app
	var singleInstance *application.SingleInstanceOptions
	if runtime.GOOS != "darwin" {
		singleInstance = &application.SingleInstanceOptions{
			UniqueID: services.AppID(),
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				appService.OnSecondInstanceLaunch(log.WithContext(context.Background()), data.Args[1:])
			},
		}
	}

	// Now build the wails3 app, wrapped with our AppService
	app := application.New(application.Options{
		Name:        appName,
		Description: appDescription,
		Services: []application.Service{
			application.NewService(appService),
			application.NewService(settingsService),
			application.NewService(accountsService),
			application.NewService(emailsService),
			application.NewService(contactsService),
			application.NewService(dockService),
		},
		Assets: application.AssetOptions{
			Handler: assetsHandler,
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		SingleInstance: singleInstance,
	})
	app.OnShutdown(func() {
		watchManager.Stop()
		caches.Close()
		log.Info().Msg("Closed caches")

		var wg sync.WaitGroup
		wg.Go(func() { appService.TrackAppExit(log.WithContext(context.Background())) })
		wg.Go(func() { util.FlushNetworkErrors(log.WithContext(context.Background())) })
		wg.Wait()
	})

	// Bootstrap (ie satisfy circular dependencies)
	appService.Bootstrap(app, caches, settingsService.CacheDir)

	return &Kanmail{
		log:             log.With().Str("component", "kanmail").Logger(),
		App:             app,
		Caches:          caches,
		AppService:      appService,
		SettingsService: settingsService,
		AccountsService: accountsService,
		EmailsService:   emailsService,
		ContactsService: contactsService,
		WatchManager:    watchManager,
	}
}

const mainWindowName = "main"

func (k *Kanmail) Run() error {
	ctx := context.Background()

	if err := upgrades.Run(ctx, k.log, k.Caches); err != nil {
		k.log.Err(err).Msg("Failed to run data upgrades")
	}

	startApp := constants.ENV_DEBUG_START_APP
	if startApp == "" {
		startApp = "emails"
	}

	options := util.WindowOptions{
		Title:   "Kanmail v2",
		AppName: startApp,
		Width:   930,
		Height:  600,
	}
	// Restore saved window position and size
	savedState, err := k.Caches.WindowStateCache.Get(ctx, mainWindowName)
	if err != nil {
		k.log.Warn().Err(err).Msg("Failed to get saved window state")
	} else if savedState != nil {
		k.log.Debug().
			Int("x", savedState.X).
			Int("y", savedState.Y).
			Int("width", savedState.Width).
			Int("height", savedState.Height).
			Str("screen_id", savedState.ScreenID).
			Msg("Restoring window state")
		options.HasPosition = true
		options.X = savedState.X
		options.Y = savedState.Y
		if savedState.Width > 100 && savedState.Height > 100 {
			options.Width = savedState.Width
			options.Height = savedState.Height
		}
	}

	if constants.ENV_DEBUG_WINDOW_WIDTH > 0 {
		options.Width = constants.ENV_DEBUG_WINDOW_WIDTH
	}
	if constants.ENV_DEBUG_WINDOW_HEIGHT > 0 {
		options.Height = constants.ENV_DEBUG_WINDOW_HEIGHT
	}

	emailsWindow := util.MakeWindow(ctx, k.App, options)
	k.AppService.SetMainWindow(emailsWindow)
	k.AppService.OpenLaunchArgs(ctx, os.Args[1:])
	util.RefreshDefaultMailApp(ctx)

	k.App.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		// Open realtime (IDLE) watches on the displayed columns
		k.WatchManager.Start(ctx)

		// No saved state: leave the window where Wails centered it
		if savedState == nil {
			return
		}

		// Initial position doesn't seem to work (macOS)?
		emailsWindow.SetPosition(options.X, options.Y)

		// When the saved screen is no longer at the saved coordinates (display
		// rearranged, monitor unplugged, screen ID changed across a cable
		// swap), the absolute coords would otherwise land on the wrong screen.
		// Look the saved screen up in the current layout and re-anchor.
		if savedState.ScreenID == "" {
			return
		}
		target := findRestoreScreen(k.App.Screen.GetAll(), savedState)
		if target == nil {
			if screen, err := emailsWindow.GetScreen(); err != nil {
				k.log.Warn().Err(err).Msg("Failed to read window screen for restore")
				return
			} else {
				target = screen
			}
		}
		if target == nil {
			return
		}
		offsetX := savedState.X - savedState.ScreenX
		offsetY := savedState.Y - savedState.ScreenY
		emailsWindow.SetPosition(target.X+offsetX, target.Y+offsetY)
	})

	var saveLock sync.Mutex
	saveWindowState := func(*application.WindowEvent) {
		saveLock.Lock()
		defer saveLock.Unlock()

		x, y := emailsWindow.Position()
		width, height := emailsWindow.Size()
		state := caches.WindowState{X: x, Y: y, Width: width, Height: height}

		if screen, err := emailsWindow.GetScreen(); err != nil {
			k.log.Warn().Err(err).Msg("Failed to read window screen for save")
		} else if screen != nil {
			state.ScreenID = screen.ID
			state.ScreenX = screen.X
			state.ScreenY = screen.Y
			state.ScreenWidth = screen.Size.Width
			state.ScreenHeight = screen.Size.Height
		}

		if err := k.Caches.WindowStateCache.Store(ctx, mainWindowName, state); err != nil {
			k.log.Warn().Err(err).Msg("Failed to save window state")
		} else {
			k.log.Debug().
				Int("x", x).
				Int("y", y).
				Int("width", width).
				Int("height", height).
				Str("screen_id", state.ScreenID).
				Msg("Saved window state")
		}
	}
	emailsWindow.OnWindowEvent(events.Common.WindowDidMove, saveWindowState)
	emailsWindow.OnWindowEvent(events.Common.WindowDidResize, saveWindowState)

	k.App.Event.OnApplicationEvent(events.Common.ApplicationLaunchedWithUrl, func(event *application.ApplicationEvent) {
		launchURL := event.Context().URL()
		if err := k.AppService.OpenMailto(ctx, launchURL); err != nil {
			k.log.Err(err).Str("url", launchURL).Msg("Failed to open launch URL")
		}
	})

	// Quit the entire app if the main window is closed
	emailsWindow.OnWindowEvent(events.Common.WindowClosing, func(event *application.WindowEvent) {
		if constants.ENV_DEBUG_NO_AUTOCLOSE != "" {
			return
		}
		k.log.Warn().Msg("Emails window closed, quitting Kanmail!")
		k.App.Quit()
	})

	return k.App.Run()
}

// findRestoreScreen returns the screen in the current layout that best matches
// the screen the window was on when state was saved. Display IDs are not
// stable across reboots or cable replugs, so we also fall back to origin
// equality (same position in the virtual desktop) and finally to any screen
// whose bounds enclose the saved screen's origin.
func findRestoreScreen(screens []*application.Screen, saved *caches.WindowState) *application.Screen {
	if saved == nil || saved.ScreenID == "" {
		return nil
	}
	for _, s := range screens {
		if s.ID == saved.ScreenID {
			return s
		}
	}
	for _, s := range screens {
		if s.X == saved.ScreenX && s.Y == saved.ScreenY {
			return s
		}
	}
	for _, s := range screens {
		if saved.ScreenX >= s.X && saved.ScreenX < s.X+s.Bounds.Width &&
			saved.ScreenY >= s.Y && saved.ScreenY < s.Y+s.Bounds.Height {
			return s
		}
	}
	return nil
}
