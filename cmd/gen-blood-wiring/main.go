// gen-blood-wiring generates the blooder-owned Blood wiring files for
// an application package: main.blood (native exports + RunCore),
// main_js.blood (web worker exports, Phase 5), rpc/handler.blood
// (dispatcher layer) and a default rpc/entrypoint.blood (only when
// missing, so user customisations survive). It scans the
// protoc-gen-blooder output in pb/.
//
// Usage: gen-blood-wiring <projectRoot>
//
// Conventions the generated code relies on (documented in the
// template README):
//   - app package name comes from package.blood
//   - generated pb code lives in pb/ (namespace <app>.pb)
//   - user handler layers live in rpc/ (namespace <app>.rpc) and are
//     named <Service>Server (EchoService -> EchoServer), implementing
//     the generated <Service>Handler services
//   - the entry-point layer is rpc.EntryPointLive implementing
//     blooder.rpc.EntryPoint
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type serviceInfo struct {
	HandlerService string // e.g. EchoServiceHandler
	DispatchFn     string // e.g. dispatch_echo_service
	ServerLayer    string // e.g. EchoServer (in <app>.rpc)
}

type hotInfo struct {
	Export  string // e.g. CalcService_Add
	Fn      string // e.g. hot_calc_service_add (in <app>.pb)
	Handler string // e.g. CalcServiceHandler
	Server  string // e.g. CalcServer (in <app>.rpc)
}

type project struct {
	root           string
	appName        string
	services       []serviceInfo
	streamingPaths []string
	hot            []hotInfo
	packageBlood   string // raw package.blood content
	hasBackgroundLoop bool // rpc/entrypoint.blood implements BackgroundLoop
	reverseSignerLayer string // rpc/*.blood layer implementing nostr.ReverseSigner, "" if none
	hasJsDbHost        bool // rpc/*.blood references concord.store.JsDb (web store branch)
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gen-blood-wiring <projectRoot>")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "gen-blood-wiring:", err)
		os.Exit(1)
	}
}

func run(root string) error {
	proj, err := scanProject(root)
	if err != nil {
		return err
	}
	if err := proj.checkSymbols(); err != nil {
		return err
	}
	files := map[string]string{
		"main.blood":        proj.renderMain(),
		"main_js.blood":     proj.renderMainJs(),
		"rpc/handler.blood": proj.renderHandler(),
	}
	// Entry point default: only when missing (user-owned thereafter).
	entryPath := filepath.Join(root, "rpc", "entrypoint.blood")
	if _, err := os.Stat(entryPath); os.IsNotExist(err) {
		files["rpc/entrypoint.blood"] = proj.renderDefaultEntrypoint()
	}
	for rel, content := range files {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

var (
	handlerServiceRe = regexp.MustCompile(`pub (?:shareable )?service (\w+Handler)\s*\{`)
	dispatchFnRe     = regexp.MustCompile(`pub fn (dispatch_\w+)\(`)
	streamingPathRe  = regexp.MustCompile(`// blooder:streaming-path (\S+)`)
	reverseSignerRe  = regexp.MustCompile(`layer\s+(\w+):\s*nostr\.ReverseSigner\b`)
	hotExportRe      = regexp.MustCompile(`// blooder:hot-export (\S+) (\S+) (\S+)`)
	packageNameRe    = regexp.MustCompile(`name:\s*"([^"]+)"`)
)

func scanProject(root string) (*project, error) {
	p := &project{root: root}
	pkgPath := filepath.Join(root, "package.blood")
	data, err := os.ReadFile(pkgPath)
	if err != nil {
		return nil, err
	}
	p.packageBlood = string(data)
	m := packageNameRe.FindStringSubmatch(p.packageBlood)
	if m == nil {
		return nil, fmt.Errorf("no package name in %s", pkgPath)
	}
	p.appName = m[1]

	if ep, err := os.ReadFile(filepath.Join(root, "rpc", "entrypoint.blood")); err == nil {
		p.hasBackgroundLoop = strings.Contains(string(ep), "BackgroundLoop")
	}

	// Host NIP-07 bridge: an app layer implementing
	// nostr.ReverseSigner (in rpc/) is wired into both entry
	// provide blocks; without one the service default
	// (ReverseSignerUnavailable) serves engine signers.
	rpcFiles, _ := filepath.Glob(filepath.Join(root, "rpc", "*.blood"))
	sort.Strings(rpcFiles)
	for _, path := range rpcFiles {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if m := reverseSignerRe.FindSubmatch(content); m != nil && p.reverseSignerLayer == "" {
			p.reverseSignerLayer = string(m[1])
		}
		if strings.Contains(string(content), "concord.store.JsDb(") {
			p.hasJsDbHost = true
		}
	}

	pbDir := filepath.Join(root, "pb")
	blooderFiles, _ := filepath.Glob(filepath.Join(pbDir, "*.blooder.blood"))
	sort.Strings(blooderFiles)
	seenSvc := map[string]bool{}
	for _, path := range blooderFiles {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		text := string(content)
		dispatchers := map[string]bool{}
		for _, dm := range dispatchFnRe.FindAllStringSubmatch(text, -1) {
			dispatchers[dm[1]] = true
		}
		for _, sm := range handlerServiceRe.FindAllStringSubmatch(text, -1) {
			handler := sm[1]
			if seenSvc[handler] {
				continue
			}
			seenSvc[handler] = true
			svcName := strings.TrimSuffix(handler, "Handler")
			dispatch := "dispatch_" + snake(svcName)
			if !dispatchers[dispatch] {
				return nil, fmt.Errorf("%s: handler service %s has no %s dispatcher (regenerate with protoc-gen-blooder)", path, handler, dispatch)
			}
			p.services = append(p.services, serviceInfo{
				HandlerService: handler,
				DispatchFn:     dispatch,
				ServerLayer:    serverLayerName(svcName),
			})
		}
		for _, pm := range streamingPathRe.FindAllStringSubmatch(text, -1) {
			p.streamingPaths = append(p.streamingPaths, pm[1])
		}
	}
	sort.Strings(p.streamingPaths)

	hotFiles, _ := filepath.Glob(filepath.Join(pbDir, "*.hot.blood"))
	sort.Strings(hotFiles)
	seenHot := map[string]bool{}
	for _, path := range hotFiles {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		for _, hm := range hotExportRe.FindAllStringSubmatch(string(content), -1) {
			export, fn, handler := hm[1], hm[2], hm[3]
			if seenHot[export] {
				continue
			}
			seenHot[export] = true
			svcName := strings.TrimSuffix(handler, "Handler")
			p.hot = append(p.hot, hotInfo{
				Export:  export,
				Fn:      fn,
				Handler: handler,
				Server:  serverLayerName(svcName),
			})
		}
	}
	sort.Slice(p.hot, func(i, j int) bool { return p.hot[i].Export < p.hot[j].Export })
	return p, nil
}

// serverLayerName derives the conventional user layer name:
// EchoService -> EchoServer, CounterService -> CounterServer.
func serverLayerName(svcName string) string {
	return strings.TrimSuffix(svcName, "Service") + "Server"
}

// snake mirrors the plugin's CamelCase -> snake_case conversion.
func snake(s string) string {
	s = strings.ReplaceAll(s, "_", "")
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// checkSymbols verifies package.blood's ffi.symbols list contains a
// name for every hot export, so the cdylib build exports them.
func (p *project) checkSymbols() error {
	var missing []string
	for _, h := range p.hot {
		if !strings.Contains(p.packageBlood, `"`+h.Export+`"`) {
			missing = append(missing, h.Export)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("package.blood ffi.symbols is missing hot export(s) %s; add them to the symbols list", strings.Join(missing, ", "))
	}
	// The web worker entry exports (main_js.blood, Phase 5) must be
	// listed too, or the wasm cdylib silently lacks them and the JS
	// host cannot initialise the module.
	for _, sym := range []string{"gd_init", "gd_deliver", "gd_pump"} {
		if !strings.Contains(p.packageBlood, `"`+sym+`"`) {
			missing = append(missing, sym)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("package.blood ffi.symbols is missing web export(s) %s; add them to the symbols list", strings.Join(missing, ", "))
	}
	return nil
}

func (p *project) renderHandler() string {
	var b strings.Builder
	b.WriteString("// Code generated by gen-blood-wiring. DO NOT EDIT.\n\n")
	fmt.Fprintf(&b, "namespace %s.rpc\n\n", p.appName)
	b.WriteString("// AppHandlerLive is the blooder.rpc.Handler layer: it tries each\n")
	b.WriteString("// generated dispatcher in order and posts 404 when none matches.\n")
	var needs []string
	needs = append(needs, "blooder.rpc.Transport", "std.tasks.Tasks")
	for _, s := range p.services {
		needs = append(needs, fmt.Sprintf("%s.pb.%s", p.appName, s.HandlerService))
	}
	fmt.Fprintf(&b, "pub layer AppHandlerLive: blooder.rpc.Handler needs { %s } {\n", strings.Join(needs, ", "))
	b.WriteString("    fn handle(ctx: blooder.rpc.Ctx, src: std.tasks.CancelSource, req: blooder.pb.RpcRequest, move poster: blooder.rpc.Poster) {\n")
	for _, s := range p.services {
		fmt.Fprintf(&b, "        if %s.pb.%s(ctx, src, req, poster) {\n            poster.finish()\n            return\n        }\n", p.appName, s.DispatchFn)
	}
	b.WriteString("        poster.emit(blooder.rpc.error_response(404, \"unknown path\"))\n")
	b.WriteString("        poster.finish()\n    }\n}\n")
	return b.String()
}

func (p *project) renderMain() string {
	var b strings.Builder
	b.WriteString("// Code generated by gen-blood-wiring. DO NOT EDIT.\n\n")
	fmt.Fprintf(&b, "namespace %s\n\n", p.appName)
	b.WriteString(`@export("InitializeDartAPI")
pub fn initialize_dart_api(api: Option<std.ffi.Ptr<u8>>) -> i64 {
    provide { blooder.dart_api.DartApi, blooder.dart_api.Shim } {
        let rc = blooder.dart_api.DartApi.initialize_api_dl(api)
        if rc == 0i64 {
            blooder.dart_api.Shim.start_core()
        }
        rc
    }
}

@export("RPC")
pub fn rpc(port: i64, payload: Option<std.ffi.Ptr<blooder.BytesContainer>>) {
    provide { blooder.dart_api.Shim } {
        blooder.dart_api.Shim.enqueue_rpc(port, payload)
    }
}

@export("FreeBytesContainer")
pub fn free_bytes_container(payload: Option<std.ffi.Ptr<blooder.BytesContainer>>) {
    provide { blooder.dart_api.Shim } {
        blooder.dart_api.Shim.free_container(payload)
    }
}

`)
	// RunCore: provide user layers + handler + entry point.
	var provides []string
	provides = append(provides,
		"blooder.dart_api.DartApi",
		"blooder.rpc.DartTransport",
		"blooder.dart_api.Shim",
		"std.tasks.PoolTasks",
		"std.sys.Host",
	)
	if p.hasNostrDep() {
		provides = append(provides, "nostr.Shim", "http.DnsLookup")
	}
	provides = append(provides,
		fmt.Sprintf("%s.rpc.AppHandlerLive", p.appName),
		fmt.Sprintf("%s.rpc.EntryPointLive", p.appName),
		// Background loops: handlers spawn via
		// blooder.rpc.spawn_background (the Shim extern above);
		// the loop body defaults to the noop unless the app's
		// entry point implements BackgroundLoop.
	)
	if !p.hasBackgroundLoop {
		provides = append(provides, "blooder.rpc.NoopBackgroundLoop")
	}
	seenServer := map[string]bool{}
	for _, s := range p.services {
		if !seenServer[s.ServerLayer] {
			seenServer[s.ServerLayer] = true
			provides = append(provides, fmt.Sprintf("%s.rpc.%s", p.appName, s.ServerLayer))
		}
	}
	if p.reverseSignerLayer != "" {
		provides = append(provides, fmt.Sprintf("%s.rpc.%s", p.appName, p.reverseSignerLayer))
	}
	if p.hasJsDbHost {
		provides = append(provides,
			"concord.store.JsDbHostSys",
			"concord.store.JsDbHostLive",
		)
	}
	b.WriteString(`/// Shim-internal: runs on the single core thread for the process
/// lifetime (blooder AGENTS.md §6). Dart never resolves this symbol.
@export("RunCore")
pub fn run_core() {
`)
	fmt.Fprintf(&b, "    provide { %s } {\n", strings.Join(provides, ", "))
	var quoted []string
	for _, path := range p.streamingPaths {
		quoted = append(quoted, fmt.Sprintf("%q", path))
	}
	fmt.Fprintf(&b, "        blooder.rpc.run_supervisor_with([%s])\n", strings.Join(quoted, ", "))
	b.WriteString("    }\n}\n")

	for _, h := range p.hot {
		fnName := "export_" + snake(h.Export)
		fmt.Fprintf(&b, "\n@export(%q)\npub fn %s(req: Option<std.ffi.Ptr<u8>>, resp: Option<std.ffi.MutPtr<u8>>) -> i32 {\n", h.Export, fnName)
		fmt.Fprintf(&b, "    provide { %s.rpc.%s, std.Unsafe } {\n        %s.pb.%s(req, resp)\n    }\n}\n", p.appName, h.Server, p.appName, h.Fn)
	}
	return b.String()
}

// hasNostrDep reports whether the app depends on nostr-blood
// (package `nostr`): such apps need the extern Shim service in
// the entry provides (their handlers call secp256k1-backed APIs
// that declare `needs { nostr.Shim }`).
func (p *project) hasNostrDep() bool {
	return strings.Contains(p.packageBlood, `name: "nostr"`)
}

// serverLayers returns the deduplicated user handler layer names
// (<app>.rpc.<Service>Server) in service order.
func (p *project) serverLayers() []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range p.services {
		if !seen[s.ServerLayer] {
			seen[s.ServerLayer] = true
			out = append(out, fmt.Sprintf("%s.rpc.%s", p.appName, s.ServerLayer))
		}
	}
	return out
}

// renderMainJs emits the web worker entry (Phase 5): the gd_* exports
// the JS host drives (blooder.web/worker.js). The shell state lives
// in a std.hot box inside blooder.web; these exports only provide
// the app's layers (WebTransport replaces DartTransport; dispatch is
// delivery-driven and synchronous, see blooder.web).
func (p *project) renderMainJs() string {
	var b strings.Builder
	b.WriteString("// Code generated by gen-blood-wiring. DO NOT EDIT.\n\n")
	fmt.Fprintf(&b, "namespace %s\n\n", p.appName)
	provides := []string{
		"blooder.web.WebTransport",
		"blooder.web.JsHost",
	}
	if p.hasNostrDep() {
		// nostr-backed apps declare Random needs (secret-key
		// generation/sealing); native RunCore gets it from
		// std.sys.Host, the web entry names the Live layer.
		// http.DnsLookup provides http.HostLookup for relay dials;
		// Poll/TlsRoots get inert test/empty layers on web (the
		// wasm relay transport is the app's web phase, not the
		// wiring's concern — dials then fail honestly).
		provides = append(provides, "nostr.Shim", "http.DnsLookup", "std.sys.Random.Live", "std.sys.Poll.Test", "std.sys.TlsRoots.Empty", "std.sys.Net.Live", "std.sys.Dns.Memory")
	}
	provides = append(provides,
		"std.tasks.PoolTasks",
		// Fail-closed filesystem + live clock for app entrypoints
		// that declare Fs/Clock needs (e.g. a store open): on web
		// there is no real Fs until the OPFS host shim lands, and
		// Empty makes such opens fail cleanly instead of trapping.
		"std.sys.Fs.Empty",
		"std.sys.Clock.Live",
		fmt.Sprintf("%s.rpc.AppHandlerLive", p.appName),
		fmt.Sprintf("%s.rpc.EntryPointLive", p.appName),
		// Shim extern for blooder.rpc.spawn_background
		// (inert on web: no supervisor loop drains the queue,
		// the shim symbol is host-stubbed).
		"blooder.dart_api.Shim",
	)
	if !p.hasBackgroundLoop {
		// gd_pump drives BackgroundLoop.pump (web background
		// steps); the noop keeps apps without a loop wired.
		provides = append(provides, "blooder.rpc.NoopBackgroundLoop")
	}
	provides = append(provides, p.serverLayers()...)
	if p.reverseSignerLayer != "" {
		provides = append(provides, fmt.Sprintf("%s.rpc.%s", p.appName, p.reverseSignerLayer))
	}
	if p.hasJsDbHost {
		provides = append(provides,
			"concord.store.JsDbHostSys",
			"concord.store.JsDbHostLive",
		)
	}
	provideList := strings.Join(provides, ", ")
	var quoted []string
	for _, path := range p.streamingPaths {
		quoted = append(quoted, fmt.Sprintf("%q", path))
	}
	paths := strings.Join(quoted, ", ")
	fmt.Fprintf(&b, `/// Create the web shell state and post the startup Done (port 0)
/// the Dart bridge answers with its Init handshake. No needs
/// clause: like RunCore, the export wires its own provide block.
@export("gd_init")
pub fn gd_init() -> u64 {
    provide { %s } {
        blooder.web.web_init_with([%s])
    }
}

@export("gd_deliver")
pub fn gd_deliver(raw: u64, data: [u8]) -> u64 {
    provide { %s } {
        blooder.web.web_deliver(raw, data)
    }
}

@export("gd_pump")
pub fn gd_pump(raw: u64, now_ms: u64) -> u64 {
    provide { %s } {
        blooder.web.web_pump(raw, now_ms)
    }
}
`, provideList, paths, provideList, provideList)
	return b.String()
}

func (p *project) renderDefaultEntrypoint() string {
	return fmt.Sprintf(`// Code generated by gen-blood-wiring (default no-op). Edit to add
// your app initialisation; the wiring generator will not overwrite
// this file once it exists.

namespace %s.rpc

/// Default entry point: no app state. Replace open() to initialise
/// (database path + app encryption key arrive from the Dart Init).
pub layer EntryPointLive: blooder.rpc.EntryPoint {
    fn open(_db_path: str, _key: str) -> bool {
        false
    }
}
`, p.appName)
}
