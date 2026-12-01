#include "abi.h"

extern int cliproxyPluginCall(char *, uint8_t *, size_t, cliproxy_buffer *);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api *stored_host;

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
