#include "abi.h"

extern int cliproxyPluginCall(char *, uint8_t *, size_t, cliproxy_buffer *);
extern void cliproxyPluginShutdown(void);
extern int32_t cliproxyPluginV2Call(uint64_t instance, uint32_t method, const cpa_frame_v2 *frame);
extern int32_t cliproxyPluginV2HostReply(uint64_t ticket, const cpa_frame_v2 *frame);
extern void cliproxyPluginV2Shutdown(uint64_t instance);

static const cliproxy_host_api *stored_host;
static cpa_host_v2 stored_host_v2;
static int has_host_v2;
static _Thread_local cpa_reply_v2 active_reply;
static _Thread_local uint64_t active_reply_ticket;
static _Thread_local uint64_t active_host_ticket;

static void release_plugin_buffer(void *ptr, size_t len) {
    (void)len;
    if (ptr != NULL) {
        free(ptr);
    }
}

static void shutdown_plugin(void) {
    cliproxyPluginShutdown();
}

#if defined(_WIN32)
__declspec(dllexport)
#else
__attribute__((visibility("default")))
#endif
int cliproxy_plugin_init(const cliproxy_host_api *host, cliproxy_plugin_api *plugin) {
    if (plugin == NULL) {
        return 1;
    }
    if (host != NULL && host->abi_version != 1) {
        return 1;
    }
    stored_host = host;
    plugin->abi_version = 1;
    plugin->call = cliproxyPluginCall;
    plugin->free_buffer = release_plugin_buffer;
    plugin->shutdown = shutdown_plugin;
    return 0;
}

int call_host_api(const char *method, const uint8_t *request, size_t request_len, cliproxy_buffer *response) {
    if (stored_host == NULL || stored_host->call == NULL) {
        return 1;
    }
    return stored_host->call(stored_host->host_ctx, method, request, request_len, response);
}

void free_host_buffer(void *ptr, size_t len) {
    if (stored_host != NULL && stored_host->free_buffer != NULL && ptr != NULL) {
        stored_host->free_buffer(ptr, len);
    }
}

static int32_t CPA_CALL dispatch_v2(uint64_t instance, uint32_t method, const cpa_frame_v2 *frame, cpa_reply_v2 reply, uint64_t ticket) {
    if (reply == NULL || frame == NULL) {
        return 1;
    }
    cpa_reply_v2 prev_reply = active_reply;
    uint64_t prev_ticket = active_reply_ticket;
    active_reply = reply;
    active_reply_ticket = ticket;
    int32_t rc = cliproxyPluginV2Call(instance, method, frame);
    active_reply = prev_reply;
    active_reply_ticket = prev_ticket;
    return rc;
}

static void CPA_CALL shutdown_v2(uint64_t instance) {
    cliproxyPluginV2Shutdown(instance);
}

CPA_EXPORT int32_t CPA_CALL cliproxy_plugin_init_v2(const cpa_host_v2 *host, cpa_plugin_v2 *plugin) {
    if (host == NULL || plugin == NULL) {
        return 1;
    }
    if (host->version != CPA_ABI_V2 || host->size < (uint32_t)sizeof(cpa_host_v2)) {
        return 1;
    }
    if ((host->features & CPA_V2_REQUIRED_MASK) != 0) {
        return 1;
    }
    if (host->instance == 0 || host->call == NULL) {
        return 1;
    }
    stored_host_v2 = *host;
    has_host_v2 = 1;
    plugin->version = CPA_ABI_V2;
    plugin->size = (uint32_t)sizeof(cpa_plugin_v2);
    plugin->features = 0;
    plugin->instance = (uint64_t)(uintptr_t)&stored_host_v2;
    plugin->call = dispatch_v2;
    plugin->shutdown = shutdown_v2;
    return 0;
}

int32_t plugin_v2_reply(const cpa_frame_v2 *frame) {
    if (active_reply == NULL || active_reply_ticket == 0 || frame == NULL) {
        return 1;
    }
    return active_reply(active_reply_ticket, frame);
}

static int32_t CPA_CALL host_reply_cb(uint64_t ticket, const cpa_frame_v2 *frame) {
    if (ticket == 0 || active_host_ticket != ticket || frame == NULL) {
        return 1;
    }
    return cliproxyPluginV2HostReply(ticket, frame);
}

int32_t plugin_v2_invoke_host(uint32_t method, const cpa_frame_v2 *frame, uint64_t ticket) {
    if (!has_host_v2 || stored_host_v2.call == NULL || frame == NULL || ticket == 0) {
        return 1;
    }
    uint64_t prev = active_host_ticket;
    active_host_ticket = ticket;
    int32_t rc = stored_host_v2.call(stored_host_v2.instance, method, frame, host_reply_cb, ticket);
    active_host_ticket = prev;
    return rc;
}

uint32_t plugin_v2_frame_size(void) {
    return (uint32_t)sizeof(cpa_frame_v2);
}

int plugin_v2_ready(void) {
    return has_host_v2;
}
