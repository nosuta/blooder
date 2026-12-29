package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixtureProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("package.blood", `Package {
    name: "blooderapp"
    toolchain: "0.0.25"
    ffi: Ffi {
        symbols: ["InitializeDartAPI", "RPC", "FreeBytesContainer", "RunCore", "CalcService_Add", "gd_init", "gd_deliver", "gd_pump"]
    }
}
`)
	write("pb/echo.blooder.blood", `namespace blooderapp.pb

pub service EchoServiceHandler {
    fn echo(req: EchoRequest) -> EchoResponse fails { blooder.rpc.RpcError }
}

pub fn dispatch_echo_service(ctx: blooder.rpc.Ctx, src: std.tasks.CancelSource, req: blooder.pb.RpcRequest, poster: blooder.rpc.Poster) -> bool needs { EchoServiceHandler, blooder.rpc.Transport, std.tasks.Tasks } {
    if req.path == "/pb.EchoService/ServerStream" {
        // blooder:streaming-path /pb.EchoService/ServerStream
        return true
    }
    false
}
`)
	write("pb/echo.hot.blood", `namespace blooderapp.pb

// blooder:hot-export CalcService_Add hot_calc_service_add CalcServiceHandler
pub fn hot_calc_service_add(req: Option<std.ffi.Ptr<u8>>, resp: Option<std.ffi.MutPtr<u8>>) -> i32 needs { CalcServiceHandler, std.Unsafe } {
    0
}
`)
	write("pb/calc.blooder.blood", `namespace blooderapp.pb

pub service CalcServiceHandler {
    fn add(req: AddRequest) -> AddResponse fails { blooder.rpc.RpcError }
}

pub fn dispatch_calc_service(_ctx: blooder.rpc.Ctx, _src: std.tasks.CancelSource, req: blooder.pb.RpcRequest, poster: blooder.rpc.Poster) -> bool needs { CalcServiceHandler, blooder.rpc.Transport, std.tasks.Tasks } {
    false
}
`)
	return root
}

func TestWiringGeneratesMainHandlerAndEntrypoint(t *testing.T) {
	root := writeFixtureProject(t)
	if err := run(root); err != nil {
		t.Fatalf("run: %v", err)
	}
	mainBlood, err := os.ReadFile(filepath.Join(root, "main.blood"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"namespace blooderapp",
		`@export("InitializeDartAPI")`,
		`@export("RunCore")`,
		"blooderapp.rpc.AppHandlerLive",
		"blooderapp.rpc.EntryPointLive",
		"blooder.rpc.NoopBackgroundLoop",
		"blooderapp.rpc.EchoServer",
		"blooderapp.rpc.CalcServer",
		`blooder.rpc.run_supervisor_with(["/pb.EchoService/ServerStream"])`,
		`@export("CalcService_Add")`,
		"provide { blooderapp.rpc.CalcServer, std.Unsafe }",
		"blooderapp.pb.hot_calc_service_add(req, resp)",
	} {
		if !strings.Contains(string(mainBlood), want) {
			t.Errorf("main.blood missing %q:\n%s", want, mainBlood)
		}
	}
	handler, _ := os.ReadFile(filepath.Join(root, "rpc", "handler.blood"))
	for _, want := range []string{
		"pub layer AppHandlerLive: blooder.rpc.Handler",
		"blooderapp.pb.dispatch_echo_service(ctx, src, req, poster)",
		"blooderapp.pb.dispatch_calc_service(ctx, src, req, poster)",
		`poster.emit(blooder.rpc.error_response(404, "unknown path"))`,
	} {
		if !strings.Contains(string(handler), want) {
			t.Errorf("rpc/handler.blood missing %q:\n%s", want, handler)
		}
	}
	mainJs, err := os.ReadFile(filepath.Join(root, "main_js.blood"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`@export("gd_init")`,
		`@export("gd_deliver")`,
		`@export("gd_pump")`,
		"blooder.web.WebTransport",
		"blooder.web.JsHost",
		"blooderapp.rpc.AppHandlerLive",
		"blooderapp.rpc.EntryPointLive",
		"blooderapp.rpc.EchoServer",
		`blooder.web.web_init_with(["/pb.EchoService/ServerStream"])`,
		"blooder.web.web_deliver(raw, data)",
		"blooder.web.web_pump(raw, now_ms)",
	} {
		if !strings.Contains(string(mainJs), want) {
			t.Errorf("main_js.blood missing %q:\n%s", want, mainJs)
		}
	}
	if strings.Contains(string(mainJs), "DartTransport") {
		t.Errorf("main_js.blood must not reference the native transport:\n%s", mainJs)
	}
	entry, _ := os.ReadFile(filepath.Join(root, "rpc", "entrypoint.blood"))
	if !strings.Contains(string(entry), "pub layer EntryPointLive: blooder.rpc.EntryPoint") {
		t.Errorf("default entrypoint not generated:\n%s", entry)
	}

	// Second run must not overwrite a user-customised entrypoint.
	custom := "// user customised\n"
	if err := os.WriteFile(filepath.Join(root, "rpc", "entrypoint.blood"), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(root); err != nil {
		t.Fatalf("second run: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(root, "rpc", "entrypoint.blood"))
	if string(after) != custom {
		t.Errorf("entrypoint was overwritten:\n%s", after)
	}
}

func TestWiringRequiresHotSymbolInPackageBlood(t *testing.T) {
	root := writeFixtureProject(t)
	pkg := filepath.Join(root, "package.blood")
	data, _ := os.ReadFile(pkg)
	if err := os.WriteFile(pkg, []byte(strings.Replace(string(data), `"CalcService_Add"`, `"Other"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	err := run(root)
	if err == nil || !strings.Contains(err.Error(), "CalcService_Add") {
		t.Fatalf("expected missing-symbol error mentioning CalcService_Add, got %v", err)
	}
}

func TestWiringProvidesReverseSignerLayerWhenPresent(t *testing.T) {
	root := writeFixtureProject(t)
	if err := os.MkdirAll(filepath.Join(root, "rpc"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "rpc", "nip07.blood")
	if err := os.WriteFile(path, []byte("namespace blooderapp.rpc\n\npub layer Nip07ReverseSigner: nostr.ReverseSigner needs { blooder.rpc.Transport, std.tasks.Tasks } {\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(root); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, rel := range []string{"main.blood", "main_js.blood"} {
		content, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), "blooderapp.rpc.Nip07ReverseSigner") {
			t.Errorf("%s missing the reverse signer layer:\n%s", rel, content)
		}
	}
}

func TestWiringProvidesJsDbHostWhenReferenced(t *testing.T) {
	root := writeFixtureProject(t)
	if err := os.MkdirAll(filepath.Join(root, "rpc"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "rpc", "entrypoint.blood")
	if err := os.WriteFile(path, []byte("namespace blooderapp.rpc\n\npub layer EntryPointLive: blooder.rpc.EntryPoint {\n    fn open(db_path: str, key: str) -> bool {\n        provide { concord.store.JsDb(db_path.clone()), concord.store.Sqlite } {\n            true\n        }\n    }\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(root); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, rel := range []string{"main.blood", "main_js.blood"} {
		content, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"concord.store.JsDbHostSys", "concord.store.JsDbHostLive"} {
			if !strings.Contains(string(content), want) {
				t.Errorf("%s missing %q:\n%s", rel, want, content)
			}
		}
	}
}
