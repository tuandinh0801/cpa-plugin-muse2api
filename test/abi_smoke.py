#!/usr/bin/env python3
"""C-ABI v1 smoke test for the compiled muse2api CLIProxyAPI plugin."""
from __future__ import annotations

import base64
import ctypes
import json
import sys
from pathlib import Path


class ClipProxyBuffer(ctypes.Structure):
    _fields_ = [
        ("ptr", ctypes.c_void_p),
        ("len", ctypes.c_size_t),
    ]


HOST_CALL_FN = ctypes.CFUNCTYPE(
    ctypes.c_int,
    ctypes.c_void_p,
    ctypes.c_char_p,
    ctypes.POINTER(ctypes.c_uint8),
    ctypes.c_size_t,
    ctypes.POINTER(ClipProxyBuffer),
)
HOST_FREE_FN = ctypes.CFUNCTYPE(None, ctypes.c_void_p, ctypes.c_size_t)


class ClipProxyHostAPI(ctypes.Structure):
    _fields_ = [
        ("abi_version", ctypes.c_uint32),
        ("host_ctx", ctypes.c_void_p),
        ("call", HOST_CALL_FN),
        ("free_buffer", HOST_FREE_FN),
    ]


PLUGIN_CALL_FN = ctypes.CFUNCTYPE(
    ctypes.c_int,
    ctypes.c_char_p,
    ctypes.POINTER(ctypes.c_uint8),
    ctypes.c_size_t,
    ctypes.POINTER(ClipProxyBuffer),
)
PLUGIN_FREE_FN = ctypes.CFUNCTYPE(None, ctypes.c_void_p, ctypes.c_size_t)
PLUGIN_SHUTDOWN_FN = ctypes.CFUNCTYPE(None)


class ClipProxyPluginAPI(ctypes.Structure):
    _fields_ = [
        ("abi_version", ctypes.c_uint32),
        ("call", PLUGIN_CALL_FN),
        ("free_buffer", PLUGIN_FREE_FN),
        ("shutdown", PLUGIN_SHUTDOWN_FN),
    ]


def main() -> int:
    if len(sys.argv) != 2:
        print(f"usage: {sys.argv[0]} <path-to-shared-lib>", file=sys.stderr)
        return 2

    lib_path = Path(sys.argv[1]).resolve()
    lib = ctypes.CDLL(str(lib_path))
    lib.cliproxy_plugin_init.argtypes = [
        ctypes.POINTER(ClipProxyHostAPI),
        ctypes.POINTER(ClipProxyPluginAPI),
    ]
    lib.cliproxy_plugin_init.restype = ctypes.c_int

    allocated: list[ctypes.Array] = []

    @HOST_CALL_FN
    def host_call(_ctx, _method, _req, _req_len, resp_ptr):
        payload = b"{}"
        buf = (ctypes.c_uint8 * len(payload)).from_buffer_copy(payload)
        allocated.append(buf)
        resp_ptr.contents.ptr = ctypes.cast(buf, ctypes.c_void_p).value
        resp_ptr.contents.len = len(payload)
        return 0

    @HOST_FREE_FN
    def host_free(_ptr, _len):
        allocated.clear()

    host = ClipProxyHostAPI(abi_version=1, host_ctx=None, call=host_call, free_buffer=host_free)
    plugin = ClipProxyPluginAPI()

    rc = lib.cliproxy_plugin_init(ctypes.byref(host), ctypes.byref(plugin))
    assert rc == 0, f"cliproxy_plugin_init failed with rc={rc}"
    assert plugin.abi_version == 1

    def call(method: str, payload: dict) -> dict:
        raw = json.dumps(payload).encode("utf-8")
        arr = (ctypes.c_uint8 * len(raw)).from_buffer_copy(raw)
        resp = ClipProxyBuffer()
        rc_call = plugin.call(method.encode("utf-8"), arr, len(raw), ctypes.byref(resp))
        assert rc_call == 0, f"plugin.call({method}) returned rc={rc_call}"
        try:
            out_bytes = ctypes.string_at(resp.ptr, resp.len)
            return json.loads(out_bytes.decode("utf-8"))
        finally:
            if resp.ptr:
                plugin.free_buffer(resp.ptr, resp.len)

    cfg_b64 = base64.b64encode(b"base_url: http://127.0.0.1:18610\nmodel_prefix: muse\n").decode("ascii")
    reg = call("plugin.register", {"config_yaml": cfg_b64})
    assert reg["ok"] is True, reg
    assert reg["result"]["schema_version"] == 16
    caps = reg["result"]["capabilities"]
    assert caps["auth_provider"] is True and caps["model_provider"] is True, caps
    assert caps["executor_model_scope"] == "oauth", caps
    assert "gemini" in caps["executor_input_formats"], caps
    assert "gemini" in caps["executor_output_formats"], caps

    auth_id = call("auth.identifier", {})
    assert auth_id["ok"] is True and auth_id["result"]["identifier"] == "muse2api", auth_id

    good_auth_b64 = base64.b64encode(b'{"type":"muse2api","label":"Muse2API Sidecar"}').decode("ascii")
    parsed_hit = call("auth.parse", {"FileName": "muse2api-sidecar.json", "RawJSON": good_auth_b64})
    assert parsed_hit["ok"] is True and parsed_hit["result"]["Handled"] is True, parsed_hit
    assert parsed_hit["result"]["Auth"]["Attributes"]["auth_kind"] == "oauth", parsed_hit

    other_auth_b64 = base64.b64encode(b'{"type":"claude","access_token":"x"}').decode("ascii")
    parsed_miss = call("auth.parse", {"FileName": "claude.json", "RawJSON": other_auth_b64})
    assert parsed_miss["ok"] is True and parsed_miss["result"]["Handled"] is False, parsed_miss

    models = call("model.static", {})
    assert models["ok"] is True, models
    ids = [m["ID"] for m in models["result"]["Models"]]
    assert ids == ["muse/muse-spark", "muse/muse-image", "muse/muse-image-2.0"], ids

    for_auth = call("model.for_auth", {})
    assert for_auth["ok"] is True and [m["ID"] for m in for_auth["result"]["Models"]] == ids, for_auth

    ident = call("executor.identifier", {})
    assert ident["ok"] is True and ident["result"]["identifier"] == "muse2api", ident

    mgmt_reg = call("management.register", {})
    assert mgmt_reg["ok"] is True, mgmt_reg
    assert len(mgmt_reg["result"]["resources"]) == 1
    routes = mgmt_reg["result"]["routes"]
    assert len(routes) == 47, f"expected 47 management routes, got {len(routes)}"
    for route in routes:
        p = route["Path"]
        assert p.startswith("/v0/management/plugins/muse2api/"), route
        assert not any(ch in p for ch in ":*%\\;?#"), f"non-static route path: {p}"
        assert ".." not in p and "//" not in p and not p.endswith("/"), f"non-canonical path: {p}"

    models_mgmt = call("management.handle", {"Method": "GET", "Path": "/v0/management/plugins/muse2api/models"})
    assert models_mgmt["ok"] is True and models_mgmt["result"]["StatusCode"] == 200, models_mgmt

    bad_id = call("management.handle", {"Method": "DELETE", "Path": "/v0/management/plugins/muse2api/accounts", "Query": {"id": ["../bad"]}})
    assert bad_id["ok"] is True and bad_id["result"]["StatusCode"] == 400, bad_id

    excluded = call("management.handle", {"Method": "GET", "Path": "/v0/management/plugins/muse2api/apikey"})
    assert excluded["ok"] is True and excluded["result"]["StatusCode"] == 404, excluded

    page = call("management.handle", {"Method": "GET", "Path": "/v0/resource/plugins/muse2api/open"})
    assert page["ok"] is True and page["result"]["StatusCode"] == 200
    html = base64.b64decode(page["result"]["Body"]).decode("utf-8")
    assert "Muse2API" in html

    plugin.shutdown()
    print(f"ABI smoke test passed for {lib_path.name}: models={ids} routes={len(routes)}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
