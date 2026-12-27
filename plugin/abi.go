// splunk-ao is a native plugin of CLIProxyAPI (CPA). It turns the traffic of the gateway into
// Splunk AO traces and asks AO Agent Control before a request, a tool call or an answer passes.
package main

/*
#include <stdint.h>
#include <stdlib.h>
typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef struct { uint32_t abi_version; void* host_ctx; void* call; void* free_buffer; } cliproxy_host_api;
typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);
typedef struct { uint32_t abi_version; cliproxy_plugin_call_fn call; cliproxy_plugin_free_fn free_buffer; cliproxy_plugin_shutdown_fn shutdown; } cliproxy_plugin_api;
extern int splunkAOCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void splunkAOFree(void*, size_t);
extern void splunkAOShutdown(void);
*/
import "C"

import (
	"encoding/json"
	"unsafe"
)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(_ *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	plugin.abi_version = 1
	plugin.call = C.cliproxy_plugin_call_fn(C.splunkAOCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.splunkAOFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.splunkAOShutdown)
	return 0
}

//export splunkAOCall
func splunkAOCall(method *C.char, request *C.uint8_t, size C.size_t, response *C.cliproxy_buffer) C.int {
	if method == nil || response == nil {
		return 1
	}
	var in []byte // memory of the host, valid during this call only
	if request != nil && size > 0 {
		in = unsafe.Slice((*byte)(unsafe.Pointer(request)), int(size))
	}
	envelope := map[string]any{"ok": true, "result": struct{}{}}
	if result, err := call(C.GoString(method), in); err != nil {
		envelope = map[string]any{"ok": false, "error": map[string]string{"code": "plugin_error", "message": err.Error()}}
	} else if result != nil {
		envelope["result"] = result
	}
	out, err := json.Marshal(envelope)
	if err != nil {
		return 1
	}
	response.ptr, response.len = C.CBytes(out), C.size_t(len(out))
	return 0
}

//export splunkAOFree
func splunkAOFree(ptr unsafe.Pointer, _ C.size_t) { C.free(ptr) }

//export splunkAOShutdown
func splunkAOShutdown() { _, _ = call("plugin.shutdown", nil) }
