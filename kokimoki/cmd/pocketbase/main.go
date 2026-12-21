package main

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/migratecmd"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/osutils"
	"github.com/dop251/goja"
	"github.com/kokimoki/pocketbase/kokimoki/background"
	"github.com/kokimoki/pocketbase/kokimoki/middleware"
	"github.com/kokimoki/pocketbase/kokimoki/pages"
)

// version is the kokimoki binary version; set with -ldflags -X main.version=...
var version = "(untracked)"

func main() {
	app := pocketbase.New()
	app.RootCmd.Version = "kokimoki " + version + " (PocketBase " + pocketbaseVersion() + ")"

	// ---------------------------------------------------------------
	// Optional plugin flags:
	// ---------------------------------------------------------------

	var hooksDir string
	app.RootCmd.PersistentFlags().StringVar(
		&hooksDir,
		"hooksDir",
		"",
		"the directory with the JS app hooks",
	)

	var hooksWatch bool
	app.RootCmd.PersistentFlags().BoolVar(
		&hooksWatch,
		"hooksWatch",
		true,
		"auto restart the app on pb_hooks file change; it has no effect on Windows",
	)

	var hooksPool int
	app.RootCmd.PersistentFlags().IntVar(
		&hooksPool,
		"hooksPool",
		15,
		"the total prewarm goja.Runtime instances for the JS app hooks execution",
	)

	var migrationsDir string
	app.RootCmd.PersistentFlags().StringVar(
		&migrationsDir,
		"migrationsDir",
		"",
		"the directory with the user defined migrations",
	)

	var automigrate bool
	app.RootCmd.PersistentFlags().BoolVar(
		&automigrate,
		"automigrate",
		true,
		"enable/disable auto migrations",
	)

	var publicDir string
	app.RootCmd.PersistentFlags().StringVar(
		&publicDir,
		"publicDir",
		defaultPublicDir(),
		"the directory to serve static files",
	)

	var indexFallback bool
	app.RootCmd.PersistentFlags().BoolVar(
		&indexFallback,
		"indexFallback",
		true,
		"fallback the request to index.html on missing static path, e.g. when pretty urls are used with SPA",
	)

	var backgroundMaxConcurrent int
	app.RootCmd.PersistentFlags().IntVar(
		&backgroundMaxConcurrent,
		"backgroundMaxConcurrent",
		4,
		"the maximum number of concurrent $background.run calls",
	)

	var backgroundMaxLifetime time.Duration
	app.RootCmd.PersistentFlags().DurationVar(
		&backgroundMaxLifetime,
		"backgroundMaxLifetime",
		15*time.Minute,
		"the maximum lifetime of a single $background.run call",
	)

	var pagesTimeout time.Duration
	app.RootCmd.PersistentFlags().DurationVar(
		&pagesTimeout,
		"pagesTimeout",
		5*time.Minute,
		"the maximum execution time of a single page request (0 = no timeout)",
	)

	var middlewareTimeout time.Duration
	app.RootCmd.PersistentFlags().DurationVar(
		&middlewareTimeout,
		"middlewareTimeout",
		5*time.Minute,
		"the maximum execution time of a single routerUseBefore function (0 = no timeout)",
	)

	app.RootCmd.ParseFlags(os.Args[1:])

	// ---------------------------------------------------------------
	// Plugins and hooks:
	// ---------------------------------------------------------------

	// our packages (the nested module)
	bg := background.New(app, background.Config{
		MaxConcurrent: backgroundMaxConcurrent,
		MaxLifetime:   backgroundMaxLifetime,
	})

	pagesDir := filepath.Join(app.DataDir(), "../pb_pages")
	pg, err := pages.New(app, pages.Config{
		FS:      os.DirFS(pagesDir),
		Watch:   app.IsDev(),
		Timeout: pagesTimeout,
	})
	if err != nil {
		log.Fatal(err)
	}

	mw := middleware.New(app, middleware.Config{
		Timeout: middlewareTimeout,
	})

	// load jsvm (pb_hooks and pb_migrations)
	jsvm.MustRegister(app, jsvm.Config{
		MigrationsDir: migrationsDir,
		HooksDir:      hooksDir,
		HooksWatch:    hooksWatch,
		HooksPoolSize: hooksPool,
		OnInit: func(vm *goja.Runtime) {
			bg.OnInit(vm)
			pg.OnInit(vm)
			mw.OnInit(vm)
		},
		OnExecutors: func(run func(call func(vm *goja.Runtime) error) error) {
			bg.OnExecutors(run)
			pg.OnExecutors(run)
			mw.OnExecutors(run)
		},
	})

	// migrate command (with js templates)
	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		TemplateLang: migratecmd.TemplateLangJS,
		Automigrate:  automigrate,
		Dir:          migrationsDir,
	})

	// static route to serves files from the provided public dir
	// (if publicDir exists and the route path is not already defined)
	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
		Func: func(e *core.ServeEvent) error {
			if !e.Router.HasRoute(http.MethodGet, "/{path...}") {
				e.Router.GET("/{path...}", apis.Static(os.DirFS(publicDir), indexFallback))
			}

			return e.Next()
		},
		Priority: 999, // execute as latest as possible to allow users to provide their own route
	})

	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

// pocketbaseVersion returns the upstream PocketBase version this binary was
// built against. Release builds set pocketbase.Version through ldflags; source
// builds read the required version of the replaced module from build info.
func pocketbaseVersion() string {
	if pocketbase.Version != "" && pocketbase.Version != "(untracked)" {
		return pocketbase.Version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path != "ganigeorgiev.com/pocketbase/pocketbase" {
				continue
			}
			if dep.Version != "" && dep.Version != "(devel)" {
				return dep.Version
			}
			if dep.Replace != nil && dep.Replace.Version != "" && dep.Replace.Version != "(devel)" {
				return dep.Replace.Version
			}
		}
	}
	return "(untracked)"
}

// the default pb_public dir location is relative to the executable
func defaultPublicDir() string {
	if osutils.IsProbablyGoRun() {
		return "./pb_public"
	}

	return filepath.Join(os.Args[0], "../pb_public")
}
