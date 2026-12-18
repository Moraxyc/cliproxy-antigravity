#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "../cmd/plugin/abi.h"

typedef int (*cliproxy_plugin_init_fn)(const cliproxy_host_api *, cliproxy_plugin_api *);


typedef int32_t (CPA_CALL *cliproxy_plugin_init_v2_fn)(const cpa_host_v2 *, cpa_plugin_v2 *);

static int v2_last_kind;
static uint64_t v2_last_meta_len;

static int32_t CPA_CALL smoke_capture_reply(uint64_t ticket, const cpa_frame_v2 *frame) {
    if (ticket == 0 || frame == NULL) {
        return 1;
    }
    v2_last_kind = (int)frame->kind;
    v2_last_meta_len = frame->metadata.len;
    return 0;
}

static int32_t CPA_CALL smoke_host_call(uint64_t instance, uint32_t method, const cpa_frame_v2 *frame, cpa_reply_v2 reply, uint64_t ticket) {
    (void)method;
    if (instance != 0x1234u || frame == NULL || reply == NULL || ticket == 0) {
        return 1;
    }
    cpa_frame_v2 out;
    memset(&out, 0, sizeof(out));
    out.size = (uint32_t)sizeof(out);
    out.kind = CPA_V2_RESULT;
    return reply(ticket, &out);
}

static void smoke_v2(const cpa_plugin_v2 *plugin, uint32_t method, uint64_t ticket) {
    cpa_frame_v2 req;
    memset(&req, 0, sizeof(req));
    req.size = (uint32_t)sizeof(req);
    req.kind = CPA_V2_REQUEST;
    v2_last_kind = 0;
    v2_last_meta_len = 0;
    int32_t rc = plugin->call(plugin->instance, method, &req, smoke_capture_reply, ticket);
    if (rc != 0 || v2_last_kind != CPA_V2_RESULT || v2_last_meta_len == 0) {
        fprintf(stderr, "v2 call method=%u failed: rc=%d kind=%d meta_len=%llu\n",
                method, rc, v2_last_kind, (unsigned long long)v2_last_meta_len);
        exit(1);
    }
}

static void run_v2_smoke(void *lib) {
    dlerror();
    void *sym2 = dlsym(lib, "cliproxy_plugin_init_v2");
    const char *sym2_err = dlerror();
    if (sym2_err != NULL || sym2 == NULL) {
        fprintf(stderr, "dlsym(cliproxy_plugin_init_v2) failed: %s\n", sym2_err ? sym2_err : "null symbol");
        exit(1);
    }
    cliproxy_plugin_init_v2_fn init2 = NULL;
    memcpy(&init2, &sym2, sizeof(init2));
    cpa_host_v2 host;
    memset(&host, 0, sizeof(host));
    host.version = CPA_ABI_V2;
    host.size = (uint32_t)sizeof(host);
    host.instance = 0x1234u;
    host.call = smoke_host_call;
    cpa_plugin_v2 plugin;
    memset(&plugin, 0, sizeof(plugin));
    plugin.size = (uint32_t)sizeof(plugin);
    int32_t rc = init2(&host, &plugin);
    if (rc != 0 || plugin.version != CPA_ABI_V2 || plugin.size < (uint32_t)sizeof(plugin) || plugin.instance == 0 || plugin.call == NULL || plugin.shutdown == NULL) {
        fprintf(stderr, "cliproxy_plugin_init_v2 failed: rc=%d version=%u size=%u instance=%llu\n",
                rc, plugin.version, plugin.size, (unsigned long long)plugin.instance);
        exit(1);
    }
    smoke_v2(&plugin, 8u, 101u); /* auth.identifier */
    plugin.shutdown(plugin.instance);
}

static char *call_plugin(const cliproxy_plugin_api *api, const char *method, const char *payload) {
    cliproxy_buffer out = {NULL, 0};
    size_t len = strlen(payload);
    uint8_t *in = len > 0 ? (uint8_t *)malloc(len) : NULL;
    if (len > 0 && in == NULL) {
        fprintf(stderr, "malloc(%zu) failed\n", len);
        exit(1);
    }
    if (len > 0) {
        memcpy(in, payload, len);
    }
    int rc = api->call((char *)method, in, len, &out);
    free(in);

    if (out.ptr == NULL || out.len == 0) {
        fprintf(stderr, "%s returned empty buffer (rc=%d)\n", method, rc);
        exit(1);
    }
    char *text = (char *)malloc(out.len + 1);
    if (text == NULL) {
        api->free_buffer(out.ptr, out.len);
        fprintf(stderr, "malloc(%zu) failed\n", out.len + 1);
        exit(1);
    }
    memcpy(text, out.ptr, out.len);
    text[out.len] = '\0';
    api->free_buffer(out.ptr, out.len);

    if (rc != 0 || strstr(text, "\"ok\":true") == NULL) {
        fprintf(stderr, "%s failed (rc=%d): %s\n", method, rc, text);
        free(text);
        exit(1);
    }
    return text;
}

static void require_substr(const char *haystack, const char *needle, const char *label) {
    if (strstr(haystack, needle) == NULL) {
        fprintf(stderr, "missing %s (%s) in response: %s\n", label, needle, haystack);
        exit(1);
    }
}

int main(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "usage: %s /path/to/cliproxy-antigravity.{so,dylib}\n", argv[0]);
        return 2;
    }

    void *lib = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (lib == NULL) {
        fprintf(stderr, "dlopen(%s) failed: %s\n", argv[1], dlerror());
        return 1;
    }

    dlerror();
    void *sym = dlsym(lib, "cliproxy_plugin_init");
    const char *sym_err = dlerror();
    if (sym_err != NULL || sym == NULL) {
        fprintf(stderr, "dlsym(cliproxy_plugin_init) failed: %s\n", sym_err ? sym_err : "null symbol");
        return 1;
    }

    cliproxy_plugin_init_fn init_fn = NULL;
    memcpy(&init_fn, &sym, sizeof(init_fn));

    cliproxy_plugin_api api;
    memset(&api, 0, sizeof(api));
    int rc = init_fn(NULL, &api);
    if (rc != 0 || api.abi_version != 1 || api.call == NULL || api.free_buffer == NULL || api.shutdown == NULL) {
        fprintf(stderr, "cliproxy_plugin_init failed: rc=%d abi_version=%u\n", rc, api.abi_version);
        return 1;
    }

    char *reg = call_plugin(&api, "plugin.register", "{\"schema_version\":13}");
    require_substr(reg, "\"schema_version\":13", "schema_version");
    require_substr(reg, "\"request_interceptor_omit_body_after\":true", "request_interceptor_omit_body_after");
    require_substr(reg, "\"executor_model_scope\":\"oauth\"", "executor_model_scope");
    require_substr(reg, "\"auth_provider\":true", "auth_provider");
    require_substr(reg, "\"model_router\":false", "model_router");
    require_substr(reg, "\"Name\":\"strip_client_metadata\"", "strip_client_metadata field");
    require_substr(reg, "\"Name\":\"auto_disable_tos\"", "auto_disable_tos field");
    require_substr(reg, "\"Name\":\"auto_disable_invalid_license\"", "auto_disable_invalid_license field");
    require_substr(reg, "\"Name\":\"model_api_max_retries\"", "model_api_max_retries field");

    const char *expected_version = getenv("EXPECTED_PLUGIN_VERSION");
    if (expected_version != NULL && expected_version[0] != '\0') {
        char needle[256];
        int n = snprintf(needle, sizeof(needle), "\"Version\":\"%s\"", expected_version);
        if (n <= 0 || (size_t)n >= sizeof(needle)) {
            fprintf(stderr, "EXPECTED_PLUGIN_VERSION too long\n");
            free(reg);
            return 1;
        }
        require_substr(reg, needle, "plugin version");
    }
    free(reg);

    char *reg11 = call_plugin(&api, "plugin.reconfigure", "{\"schema_version\":11}");
    require_substr(reg11, "\"schema_version\":11", "negotiated schema_version 11");
    free(reg11);

    char *models = call_plugin(&api, "model.register", "{}");
    require_substr(models, "\"agy/default\"", "default model");
    free(models);

    api.shutdown();
    run_v2_smoke(lib);
    printf("ABI smoke test passed: %s\n", argv[1]);
    return 0;
}
