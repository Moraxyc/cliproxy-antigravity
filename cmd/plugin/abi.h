#pragma once

#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

typedef struct {
    void *ptr;
    size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void *, const char *, const uint8_t *, size_t, cliproxy_buffer *);
typedef void (*cliproxy_host_free_fn)(void *, size_t);

typedef struct {
    uint32_t abi_version;
    void *host_ctx;
    cliproxy_host_call_fn call;
    cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char *, uint8_t *, size_t, cliproxy_buffer *);
typedef void (*cliproxy_plugin_free_fn)(void *, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
    uint32_t abi_version;
    cliproxy_plugin_call_fn call;
    cliproxy_plugin_free_fn free_buffer;
    cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

int call_host_api(const char *method, const uint8_t *request, size_t request_len, cliproxy_buffer *response);
void free_host_buffer(void *ptr, size_t len);

#if defined(_WIN32)
#define CPA_CALL __stdcall
#define CPA_EXPORT __declspec(dllexport)
#else
#define CPA_CALL
#define CPA_EXPORT __attribute__((visibility("default")))
#endif

#define CPA_ABI_V2 2u
#define CPA_V2_REQUEST 1u
#define CPA_V2_RESULT 2u
#define CPA_V2_FAILURE 3u
#define CPA_V2_REQUIRED_MASK UINT64_C(0xffffffff00000000)

typedef struct {
    const uint8_t *ptr;
    uint64_t len;
} cpa_view_v2;

typedef struct {
    uint32_t size, kind, flags, count;
    cpa_view_v2 metadata;
    const cpa_view_v2 *segments;
} cpa_frame_v2;

typedef int32_t (CPA_CALL *cpa_reply_v2)(uint64_t ticket, const cpa_frame_v2 *frame);
typedef int32_t (CPA_CALL *cpa_call_v2)(uint64_t instance, uint32_t method, const cpa_frame_v2 *frame, cpa_reply_v2 reply, uint64_t ticket);
typedef void (CPA_CALL *cpa_shutdown_v2)(uint64_t instance);

typedef struct {
    uint32_t version, size;
    uint64_t features, instance;
    cpa_call_v2 call;
} cpa_host_v2;

typedef struct {
    uint32_t version, size;
    uint64_t features, instance;
    cpa_call_v2 call;
    cpa_shutdown_v2 shutdown;
} cpa_plugin_v2;

typedef int32_t (CPA_CALL *cpa_init_v2)(const cpa_host_v2 *, cpa_plugin_v2 *);

int32_t plugin_v2_invoke_host(uint32_t method, const cpa_frame_v2 *frame, uint64_t ticket);
int32_t plugin_v2_reply(const cpa_frame_v2 *frame);
uint32_t plugin_v2_frame_size(void);
int plugin_v2_ready(void);
