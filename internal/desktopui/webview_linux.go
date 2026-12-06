//go:build linux

package desktopui

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/ebitengine/purego"
)

const (
	gtkWindowToplevel = 0

	webkitPolicyDecisionTypeNavigationAction = 0
	webkitPolicyDecisionTypeNewWindowAction  = 1

	webkitCacheModelDocumentViewer = 0
)

type gtkWebKitLibs struct {
	gtkHandle     uintptr
	gobjectHandle uintptr
	glibHandle    uintptr
	webkitHandle  uintptr

	gtkInitCheck                func(argc *int32, argv *uintptr) int32
	gtkWindowNew                func(windowType int32) uintptr
	gtkWindowSetTitle           func(window uintptr, title string)
	gtkWindowSetDefaultSize     func(window uintptr, width, height int32)
	gtkWindowSetDefaultIconName func(name string)
	gtkWindowSetIconName        func(window uintptr, name string)
	gtkWindowSetIconFromFile    func(window uintptr, filename string, err uintptr) int32
	gtkWindowPresent            func(window uintptr)
	gtkWidgetSetSizeRequest     func(widget uintptr, width, height int32)
	gtkContainerAdd             func(container uintptr, widget uintptr)
	gtkWidgetShowAll            func(widget uintptr)
	gtkMain                     func()
	gtkMainQuit                 func()

	gSignalConnectData func(instance uintptr, detailedSignal string, cHandler uintptr, data uintptr, destroyData uintptr, connectFlags uint32) uint
	gIdleAdd           func(function uintptr, data uintptr) uint32
	gSetPrgname        func(prgname string)

	gdkSetProgramClass func(programClass string)

	webkitWebViewNew                                  func() uintptr
	webkitWebViewLoadURI                              func(webView uintptr, uri string)
	webkitPolicyDecisionIgnore                        func(decision uintptr)
	webkitNavigationPolicyDecisionGetNavigationAction func(decision uintptr) uintptr
	webkitNavigationActionGetRequest                  func(action uintptr) uintptr
	webkitURIRequestGetURI                            func(request uintptr) string

	webkitWebViewGetContext                           func(webView uintptr) uintptr
	webkitWebContextSetCacheModel                     func(ctx uintptr, model int32)
	webkitWebViewGetSettings                          func(webView uintptr) uintptr
	webkitSettingsSetEnableDNSPrefetching             func(settings uintptr, enabled int32)
	webkitSettingsSetEnableHyperlinkAuditing          func(settings uintptr, enabled int32)
	webkitSettingsSetAllowFileAccessFromFileURLs      func(settings uintptr, allowed int32)
	webkitSettingsSetAllowUniversalAccessFromFileURLs func(settings uintptr, allowed int32)
}

var (
	libsOnce      sync.Once
	cachedLibs    *gtkWebKitLibs
	cachedLibsErr error
)

func bindLibFunc(fptr any, handle uintptr, name string) error {
	sym, err := purego.Dlsym(handle, name)
	if err != nil {
		return fmt.Errorf("dlsym %s: %w", name, err)
	}
	purego.RegisterFunc(fptr, sym)
	return nil
}

func loadGTKWebKitLibs() (*gtkWebKitLibs, error) {
	libsOnce.Do(func() {
		cachedLibs, cachedLibsErr = initGTKWebKitLibs()
	})
	return cachedLibs, cachedLibsErr
}

func initGTKWebKitLibs() (*gtkWebKitLibs, error) {
	const flags = purego.RTLD_LAZY | purego.RTLD_GLOBAL

	glibHandle, err := purego.Dlopen("libglib-2.0.so.0", flags)
	if err != nil {
		return nil, fmt.Errorf("%w: load libglib-2.0.so.0: %v", errNativeUnavailable, err)
	}

	gobjectHandle, err := purego.Dlopen("libgobject-2.0.so.0", flags)
	if err != nil {
		return nil, fmt.Errorf("%w: load libgobject-2.0.so.0: %v", errNativeUnavailable, err)
	}

	gtkHandle, err := purego.Dlopen("libgtk-3.so.0", flags)
	if err != nil {
		return nil, fmt.Errorf("%w: load libgtk-3.so.0: %v", errNativeUnavailable, err)
	}

	webkitHandle, err := purego.Dlopen("libwebkit2gtk-4.1.so.0", flags)
	if err != nil {
		webkitHandle, err = purego.Dlopen("libwebkit2gtk-4.0.so.37", flags)
		if err != nil {
			return nil, fmt.Errorf("%w: load libwebkit2gtk-4.1.so.0 / 4.0.so.37: %v", errNativeUnavailable, err)
		}
	}

	libs := &gtkWebKitLibs{
		gtkHandle:     gtkHandle,
		gobjectHandle: gobjectHandle,
		glibHandle:    glibHandle,
		webkitHandle:  webkitHandle,
	}

	bindings := []struct {
		fptr   any
		handle uintptr
		name   string
	}{
		{&libs.gtkInitCheck, gtkHandle, "gtk_init_check"},
		{&libs.gtkWindowNew, gtkHandle, "gtk_window_new"},
		{&libs.gtkWindowSetTitle, gtkHandle, "gtk_window_set_title"},
		{&libs.gtkWindowSetDefaultSize, gtkHandle, "gtk_window_set_default_size"},
		{&libs.gtkWindowPresent, gtkHandle, "gtk_window_present"},
		{&libs.gtkWidgetSetSizeRequest, gtkHandle, "gtk_widget_set_size_request"},
		{&libs.gtkContainerAdd, gtkHandle, "gtk_container_add"},
		{&libs.gtkWidgetShowAll, gtkHandle, "gtk_widget_show_all"},
		{&libs.gtkMain, gtkHandle, "gtk_main"},
		{&libs.gtkMainQuit, gtkHandle, "gtk_main_quit"},

		{&libs.gSignalConnectData, gobjectHandle, "g_signal_connect_data"},
		{&libs.gIdleAdd, glibHandle, "g_idle_add"},

		{&libs.webkitWebViewNew, webkitHandle, "webkit_web_view_new"},
		{&libs.webkitWebViewLoadURI, webkitHandle, "webkit_web_view_load_uri"},
		{&libs.webkitPolicyDecisionIgnore, webkitHandle, "webkit_policy_decision_ignore"},
		{&libs.webkitNavigationPolicyDecisionGetNavigationAction, webkitHandle, "webkit_navigation_policy_decision_get_navigation_action"},
		{&libs.webkitNavigationActionGetRequest, webkitHandle, "webkit_navigation_action_get_request"},
		{&libs.webkitURIRequestGetURI, webkitHandle, "webkit_uri_request_get_uri"},
	}

	for _, b := range bindings {
		if err := bindLibFunc(b.fptr, b.handle, b.name); err != nil {
			return nil, fmt.Errorf("%w: %v", errNativeUnavailable, err)
		}
	}

	// Best-effort bindings for Wayland app_id, X11 WM_CLASS, and window icon.
	_ = bindLibFunc(&libs.gSetPrgname, glibHandle, "g_set_prgname")
	_ = bindLibFunc(&libs.gtkWindowSetDefaultIconName, gtkHandle, "gtk_window_set_default_icon_name")
	_ = bindLibFunc(&libs.gtkWindowSetIconName, gtkHandle, "gtk_window_set_icon_name")
	_ = bindLibFunc(&libs.gtkWindowSetIconFromFile, gtkHandle, "gtk_window_set_icon_from_file")
	if gdkHandle, err := purego.Dlopen("libgdk-3.so.0", flags); err == nil {
		_ = bindLibFunc(&libs.gdkSetProgramClass, gdkHandle, "gdk_set_program_class")
	}

	// Best-effort bindings for WebKit cache disabling and security hardening.
	_ = bindLibFunc(&libs.webkitWebViewGetContext, webkitHandle, "webkit_web_view_get_context")
	_ = bindLibFunc(&libs.webkitWebContextSetCacheModel, webkitHandle, "webkit_web_context_set_cache_model")
	_ = bindLibFunc(&libs.webkitWebViewGetSettings, webkitHandle, "webkit_web_view_get_settings")
	_ = bindLibFunc(&libs.webkitSettingsSetEnableDNSPrefetching, webkitHandle, "webkit_settings_set_enable_dns_prefetching")
	_ = bindLibFunc(&libs.webkitSettingsSetEnableHyperlinkAuditing, webkitHandle, "webkit_settings_set_enable_hyperlink_auditing")
	_ = bindLibFunc(&libs.webkitSettingsSetAllowFileAccessFromFileURLs, webkitHandle, "webkit_settings_set_allow_file_access_from_file_urls")
	_ = bindLibFunc(&libs.webkitSettingsSetAllowUniversalAccessFromFileURLs, webkitHandle, "webkit_settings_set_allow_universal_access_from_file_urls")

	return libs, nil
}

func openNative(ctx context.Context, targetURL string, opts Options) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var presentRequested atomic.Pointer[func()]
	var quitRequested atomic.Pointer[func()]
	cleanup, alreadyRunning, instErr := acquireSingleInstance(
		instanceSocketPath(),
		func() {
			if fn := presentRequested.Load(); fn != nil && *fn != nil {
				(*fn)()
			}
		},
		func() {
			if fn := quitRequested.Load(); fn != nil && *fn != nil {
				(*fn)()
			}
		},
	)
	var cleanupOnce sync.Once
	if instErr == nil {
		if alreadyRunning {
			return nil
		}
		defer func() {
			cleanupOnce.Do(cleanup)
		}()
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	libs, err := loadGTKWebKitLibs()
	if err != nil {
		return err
	}

	// Set GLib prgname / GDK program class before gtk_init_check so Wayland
	// assigns xdg_toplevel app_id="driveway" instead of the generic fallback.
	if libs.gSetPrgname != nil {
		libs.gSetPrgname(appID)
	}
	if libs.gdkSetProgramClass != nil {
		libs.gdkSetProgramClass(appID)
	}
	iconPath := ensureDesktopIcon("", resolveXDGDataDirs())

	if libs.gtkInitCheck(nil, nil) == 0 {
		return fmt.Errorf("%w: gtk_init_check returned 0", errNativeUnavailable)
	}

	if libs.gtkWindowSetDefaultIconName != nil {
		libs.gtkWindowSetDefaultIconName(appID)
	}

	win := libs.gtkWindowNew(gtkWindowToplevel)
	if win == 0 {
		return fmt.Errorf("%w: gtk_window_new returned null", errNativeUnavailable)
	}
	libs.gtkWindowSetTitle(win, opts.Title)
	libs.gtkWindowSetDefaultSize(win, int32(opts.Width), int32(opts.Height))
	libs.gtkWidgetSetSizeRequest(win, minWidth, minHeight)
	if libs.gtkWindowSetIconName != nil {
		libs.gtkWindowSetIconName(win, appID)
	}
	if iconPath != "" && libs.gtkWindowSetIconFromFile != nil {
		libs.gtkWindowSetIconFromFile(win, iconPath, 0)
	}

	wv := libs.webkitWebViewNew()
	if wv == 0 {
		return fmt.Errorf("%w: webkit_web_view_new returned null", errNativeUnavailable)
	}
	configureWebKitSecurity(libs, wv)
	libs.gtkContainerAdd(win, wv)

	var quitting atomic.Bool

	destroyCb := purego.NewCallback(func(widget, userData uintptr) {
		quitting.Store(true)
		libs.gtkMainQuit()
	})
	libs.gSignalConnectData(win, "destroy", destroyCb, 0, 0, 0)

	handleExternalURI := func(uri string) {
		if uri == "" || uri == "about:blank" {
			return
		}
		if !IsLocalWebUIURL(uri, targetURL) && isAllowedExternalURI(uri) {
			go func() {
				_ = opts.FallbackOpen(uri)
			}()
		}
	}

	decidePolicyCb := purego.NewCallback(func(webView, decision uintptr, decisionType int32, userData uintptr) int32 {
		if decisionType != webkitPolicyDecisionTypeNavigationAction &&
			decisionType != webkitPolicyDecisionTypeNewWindowAction {
			return 0
		}
		action := libs.webkitNavigationPolicyDecisionGetNavigationAction(decision)
		if action == 0 {
			return 0
		}
		req := libs.webkitNavigationActionGetRequest(action)
		if req == 0 {
			return 0
		}
		uri := libs.webkitURIRequestGetURI(req)
		if uri != "" && uri != "about:blank" && !IsLocalWebUIURL(uri, targetURL) {
			handleExternalURI(uri)
			libs.webkitPolicyDecisionIgnore(decision)
			return 1
		}
		return 0
	})
	libs.gSignalConnectData(wv, "decide-policy", decidePolicyCb, 0, 0, 0)

	createCb := purego.NewCallback(func(webView, navAction, userData uintptr) uintptr {
		if navAction != 0 {
			if req := libs.webkitNavigationActionGetRequest(navAction); req != 0 {
				uri := libs.webkitURIRequestGetURI(req)
				handleExternalURI(uri)
			}
		}
		return 0
	})
	libs.gSignalConnectData(wv, "create", createCb, 0, 0, 0)

	presentCb := purego.NewCallback(func(data uintptr) int32 {
		if !quitting.Load() {
			libs.gtkWindowPresent(win)
		}
		return 0
	})
	presentFn := func() {
		if !quitting.Load() {
			libs.gIdleAdd(presentCb, 0)
		}
	}
	presentRequested.Store(&presentFn)

	quitCb := purego.NewCallback(func(data uintptr) int32 {
		libs.gtkMainQuit()
		return 0
	})
	quitFn := func() {
		if quitting.CompareAndSwap(false, true) {
			libs.gIdleAdd(quitCb, 0)
		}
	}
	quitRequested.Store(&quitFn)

	mainDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			if quitting.CompareAndSwap(false, true) {
				libs.gIdleAdd(quitCb, 0)
			}
		case <-mainDone:
		}
	}()

	libs.webkitWebViewLoadURI(wv, targetURL)
	libs.gtkWidgetShowAll(win)
	libs.gtkMain()

	quitting.Store(true)
	close(mainDone)
	if cleanup != nil {
		cleanupOnce.Do(cleanup)
	}

	runtime.KeepAlive(destroyCb)
	runtime.KeepAlive(decidePolicyCb)
	runtime.KeepAlive(createCb)
	runtime.KeepAlive(presentCb)
	runtime.KeepAlive(quitCb)

	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func configureWebKitSecurity(libs *gtkWebKitLibs, wv uintptr) {
	if libs.webkitWebViewGetContext != nil && libs.webkitWebContextSetCacheModel != nil {
		if wbCtx := libs.webkitWebViewGetContext(wv); wbCtx != 0 {
			libs.webkitWebContextSetCacheModel(wbCtx, webkitCacheModelDocumentViewer)
		}
	}
	if libs.webkitWebViewGetSettings == nil {
		return
	}
	settings := libs.webkitWebViewGetSettings(wv)
	if settings == 0 {
		return
	}
	if libs.webkitSettingsSetEnableDNSPrefetching != nil {
		libs.webkitSettingsSetEnableDNSPrefetching(settings, 0)
	}
	if libs.webkitSettingsSetEnableHyperlinkAuditing != nil {
		libs.webkitSettingsSetEnableHyperlinkAuditing(settings, 0)
	}
	if libs.webkitSettingsSetAllowFileAccessFromFileURLs != nil {
		libs.webkitSettingsSetAllowFileAccessFromFileURLs(settings, 0)
	}
	if libs.webkitSettingsSetAllowUniversalAccessFromFileURLs != nil {
		libs.webkitSettingsSetAllowUniversalAccessFromFileURLs(settings, 0)
	}
}
