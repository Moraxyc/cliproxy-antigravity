#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "../cmd/plugin/abi.h"

typedef int (*cliproxy_plugin_init_fn)(const cliproxy_host_api *, cliproxy_plugin_api *);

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
    printf("ABI smoke test passed: %s\n", argv[1]);
    return 0;
}
