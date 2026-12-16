/*
 * kild_component.h: the C ABI of a native Kild component (ABI version 1, D99).
 *
 * A native component is a shared library (.so, .dll, .dylib) that kild never
 * loads itself: the separate kild-shim process loads it and serves it as an
 * ordinary process-mode component, so a crash in the library is a component
 * crash (restarted with backoff), never a platform crash.
 *
 * Package it as a drop-in .kpkg with run.mode: native (docs/04-component-system.md).
 *
 * Messages are Protobuf, the same contracts every component speaks
 * (proto/kild/component/v1, proto/kild/<kind>/v1). Every library must answer
 * at least GetInfo and Configure of kild.component.v1.ComponentService, then
 * the methods of its kind's service.
 *
 * Rules (the pitfalls of native module ABIs such as nginx's and Envoy's):
 *   - Export these symbols with C linkage (extern "C" in C++, #[no_mangle]
 *     extern "C" in Rust). Never let an exception or a Rust panic unwind out
 *     of them: catch it and return KILD_INTERNAL with a message.
 *   - Memory: the request buffer belongs to the shim and is valid only during
 *     the call. A response buffer you return belongs to you until the shim
 *     hands it back through kild_v1_free; allocate it however you like.
 *   - Threads: calls are serialised unless kild_v1_flags returns
 *     KILD_FLAG_THREAD_SAFE. kild_v1_init runs once, before any call, and
 *     kild_v1_shutdown once, after the last.
 *   - Logs: write JSON lines ({"level":"info","msg":"…"}) or plain text to
 *     stderr; they appear in the component's log view. Never write to stdout:
 *     it carries the shim's handshake.
 *   - Do not install signal handlers or call exit(): the shim and the host
 *     own the process lifecycle.
 *   - Compatibility: an ABI 1 export never changes once released. A breaking
 *     change gets new symbols (kild_v2_*) and kild_abi_version() == 2.
 */
#ifndef KILD_COMPONENT_H
#define KILD_COMPONENT_H

#include <stddef.h>
#include <stdint.h>

#ifdef _WIN32
#define KILD_EXPORT __declspec(dllexport)
#else
#define KILD_EXPORT __attribute__((visibility("default")))
#endif

#ifdef __cplusplus
extern "C" {
#endif

#define KILD_ABI_VERSION 1

/* Return codes of kild_v1_call: 0, or a gRPC status code. */
#define KILD_OK 0
#define KILD_INVALID_ARGUMENT 3
#define KILD_NOT_FOUND 5
#define KILD_FAILED_PRECONDITION 9
#define KILD_UNIMPLEMENTED 12 /* the method is not offered: the shim falls back to its default */
#define KILD_INTERNAL 13
#define KILD_UNAVAILABLE 14

/* Bits of kild_v1_flags. */
#define KILD_FLAG_THREAD_SAFE 1u

/* Required. Must return KILD_ABI_VERSION. */
KILD_EXPORT uint32_t kild_abi_version(void);

/*
 * Required. Runs one unary method.
 *   method   NUL-terminated gRPC path, e.g. "/kild.component.v1.ComponentService/GetInfo"
 *   req      the request message (may be NULL when req_len is 0)
 *   resp     set it to the response message (or, on error, a UTF-8 message), or leave NULL for an empty one
 * Returns KILD_OK, or a status code (then *resp, if set, is the error text).
 * "/kild.native.v1.Native/Health" is the optional health check: return
 * KILD_UNIMPLEMENTED or KILD_OK when healthy.
 */
KILD_EXPORT int32_t kild_v1_call(const char *method, const uint8_t *req, size_t req_len,
                                 uint8_t **resp, size_t *resp_len);

/* Required. Frees a buffer kild_v1_call returned. */
KILD_EXPORT void kild_v1_free(uint8_t *buf, size_t len);

/* Optional. Called once after loading with {"instanceId","stateDir","logLevel"} as JSON. Non-zero aborts the start. */
KILD_EXPORT int32_t kild_v1_init(const uint8_t *env_json, size_t len);

/* Optional. KILD_FLAG_* bits. */
KILD_EXPORT uint32_t kild_v1_flags(void);

/* Optional. Called once on a graceful stop. */
KILD_EXPORT void kild_v1_shutdown(void);

#ifdef __cplusplus
}
#endif

#endif /* KILD_COMPONENT_H */
