/*
 * nixpm-mold-cc — Purpose-built for Nix direct Rust -> ld.mold ELF linker shim.
 *
 * Replaces the 4-process `gcc-wrapper (bash) -> gcc -> collect2 -> ld.mold` chain
 * with ONE tiny compiled C binary (~16 KiB) that translates GCC-style rustc flags
 * (-Wl,..., @rspfile, -shared) and execv()s immutable ld.mold directly with the
 * exact /nix/store CRT objects, dynamic linker, and glibc/libgcc paths.
 *
 * Zero bash, zero gcc, zero collect2, zero ~200 MiB gcc compiler in the closure!
 */
#include <ctype.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

typedef struct {
    char **items;
    size_t len;
    size_t cap;
} StrVec;

static void vec_push(StrVec *v, char *s) {
    if (v->len == v->cap) {
        v->cap = v->cap ? v->cap * 2 : 64;
        v->items = (char **)realloc(v->items, v->cap * sizeof(char *));
        if (!v->items) {
            perror("nixpm-mold-cc: realloc");
            _exit(1);
        }
    }
    v->items[v->len++] = s;
}

static char *xstrdup(const char *s) {
    char *p = strdup(s);
    if (!p) {
        perror("nixpm-mold-cc: strdup");
        _exit(1);
    }
    return p;
}

/* Expand GCC/rustc @response-file arguments (supporting single/double quotes & escapes). */
static void expand_rsp_file(StrVec *raw, const char *path) {
    FILE *f = fopen(path, "rb");
    if (!f) {
        fprintf(stderr, "nixpm-mold-cc: cannot open response file %s\n", path);
        _exit(1);
    }
    fseek(f, 0, SEEK_END);
    long sz = ftell(f);
    fseek(f, 0, SEEK_SET);
    char *buf = (char *)malloc((size_t)sz + 1);
    if (!buf) {
        perror("nixpm-mold-cc: malloc");
        _exit(1);
    }
    size_t n = fread(buf, 1, (size_t)sz, f);
    buf[n] = '\0';
    fclose(f);

    char *tok = (char *)malloc((size_t)sz + 1);
    size_t i = 0;
    while (i < n) {
        while (i < n && isspace((unsigned char)buf[i])) i++;
        if (i >= n) break;
        size_t tlen = 0;
        char quote = 0;
        while (i < n) {
            char c = buf[i++];
            if (quote) {
                if (c == '\\' && quote == '"' && i < n) {
                    tok[tlen++] = buf[i++];
                } else if (c == quote) {
                    quote = 0;
                } else {
                    tok[tlen++] = c;
                }
            } else {
                if (isspace((unsigned char)c)) break;
                if (c == '"' || c == '\'') {
                    quote = c;
                } else if (c == '\\' && i < n) {
                    tok[tlen++] = buf[i++];
                } else {
                    tok[tlen++] = c;
                }
            }
        }
        tok[tlen] = '\0';
        vec_push(raw, xstrdup(tok));
    }
    free(tok);
    free(buf);
}

int main(int argc, char **argv) {
    StrVec raw = {0};
    for (int i = 1; i < argc; i++) {
        if (argv[i][0] == '@' && argv[i][1] != '\0') {
            expand_rsp_file(&raw, argv[i] + 1);
        } else {
            vec_push(&raw, argv[i]);
        }
    }

    int is_shared = 0;
    int is_static = 0;
    int no_pie = 0;
    for (size_t i = 0; i < raw.len; i++) {
        if (strcmp(raw.items[i], "-shared") == 0) is_shared = 1;
        else if (strcmp(raw.items[i], "-static") == 0) is_static = 1;
        else if (strcmp(raw.items[i], "-no-pie") == 0 || strcmp(raw.items[i], "-nopie") == 0) no_pie = 1;
    }

    StrVec out = {0};
    vec_push(&out, MOLD_BIN);
    vec_push(&out, "--eh-frame-hdr");
    vec_push(&out, "-m");
    vec_push(&out, EMULATION);
    if (!is_static) {
        /* Purpose-built for Nix ELF runtime compaction:
         * - --hash-style=gnu drops legacy SysV .hash (glibc 2.5+ only needs .gnu.hash)
         * - --icf=safe folds identical monomorphized Rust generic functions safely
         * - -z pack-relative-relocs (DT_RELR) compresses PIE relocations ~90% (glibc 2.36+)
         */
        vec_push(&out, "--hash-style=gnu");
        vec_push(&out, "--icf=safe");
        vec_push(&out, "-z");
        vec_push(&out, "pack-relative-relocs");
    }

    if (is_shared) {
        vec_push(&out, "-shared");
        vec_push(&out, GLIBC_LIB "/crti.o");
        vec_push(&out, CRT_DIR "/crtbeginS.o");
    } else if (is_static) {
        vec_push(&out, "-static");
        vec_push(&out, GLIBC_LIB "/crt1.o");
        vec_push(&out, GLIBC_LIB "/crti.o");
        vec_push(&out, CRT_DIR "/crtbeginT.o");
    } else {
        vec_push(&out, "-dynamic-linker");
        vec_push(&out, DYN_LINKER);
        if (!no_pie) {
            vec_push(&out, "-pie");
            vec_push(&out, GLIBC_LIB "/Scrt1.o");
            vec_push(&out, GLIBC_LIB "/crti.o");
            vec_push(&out, CRT_DIR "/crtbeginS.o");
        } else {
            vec_push(&out, GLIBC_LIB "/crt1.o");
            vec_push(&out, GLIBC_LIB "/crti.o");
            vec_push(&out, CRT_DIR "/crtbegin.o");
        }
    }

    for (size_t i = 0; i < raw.len; i++) {
        char *a = raw.items[i];
        /* Translate GCC -Wl,flag1,flag2 -> flag1 flag2 */
        if (strncmp(a, "-Wl,", 4) == 0) {
            char *copy = xstrdup(a + 4);
            char *p = copy;
            while (p && *p) {
                char *comma = strchr(p, ',');
                if (comma) *comma = '\0';
                if (*p && strcmp(p, "--eh-frame-hdr") != 0) {
                    vec_push(&out, p);
                }
                p = comma ? comma + 1 : NULL;
            }
            continue;
        }
        /* Ignore GCC-driver-only flags */
        if (strcmp(a, "-m64") == 0 ||
            strcmp(a, "-m32") == 0 ||
            strcmp(a, "-fPIC") == 0 ||
            strcmp(a, "-fPIE") == 0 ||
            strcmp(a, "-pic") == 0 ||
            strcmp(a, "-pie") == 0 ||
            strcmp(a, "-no-pie") == 0 ||
            strcmp(a, "-nopie") == 0 ||
            strcmp(a, "-shared") == 0 ||
            strcmp(a, "-static") == 0 ||
            strcmp(a, "-nodefaultlibs") == 0 ||
            strcmp(a, "-nostartfiles") == 0 ||
            strcmp(a, "-pthread") == 0 ||
            strcmp(a, "-rdynamic") == 0 ||
            strncmp(a, "-fuse-ld=", 9) == 0 ||
            strncmp(a, "-B", 2) == 0) {
            if (strcmp(a, "-rdynamic") == 0) {
                vec_push(&out, "-export-dynamic");
            } else if (strcmp(a, "-pthread") == 0) {
                vec_push(&out, "-lpthread");
            }
            continue;
        }
        if (strcmp(a, "-lgcc_s") == 0 && !is_static) {
            vec_push(&out, GCC_LIB "/libgcc_s.so.1");
            continue;
        }
        if (strcmp(a, "-lgcc") == 0) {
            vec_push(&out, CRT_DIR "/libgcc.a");
            continue;
        }
        if (strcmp(a, "-lc") == 0 && !is_static) {
            vec_push(&out, GLIBC_LIB "/libc.so");
            continue;
        }
        if (strcmp(a, "-o") == 0 && i + 1 < raw.len) {
            vec_push(&out, a);
            vec_push(&out, raw.items[++i]);
            continue;
        }
        vec_push(&out, a);
    }

    /* Immutable Nix runtime library paths + direct /nix/store libgcc paths (0 -L probes!) */
    vec_push(&out, "-L" GLIBC_LIB);
    vec_push(&out, "-L" GCC_LIB);
    vec_push(&out, "-L" CRT_DIR);
    vec_push(&out, "-rpath");
    vec_push(&out, GLIBC_LIB);
    vec_push(&out, "-rpath");
    vec_push(&out, GCC_LIB);
    if (!is_static) {
        vec_push(&out, "--as-needed");
        vec_push(&out, GCC_LIB "/libgcc_s.so.1");
        vec_push(&out, "--no-as-needed");
    }
    vec_push(&out, CRT_DIR "/libgcc.a");
    if (!is_static) {
        vec_push(&out, GLIBC_LIB "/libc.so");
    } else {
        vec_push(&out, "-lc");
    }
    if (!is_static) {
        vec_push(&out, "--as-needed");
        vec_push(&out, GCC_LIB "/libgcc_s.so.1");
        vec_push(&out, "--no-as-needed");
    }
    vec_push(&out, CRT_DIR "/libgcc.a");

    if (is_shared || (!is_static && !no_pie)) {
        vec_push(&out, CRT_DIR "/crtendS.o");
    } else {
        vec_push(&out, CRT_DIR "/crtend.o");
    }
    vec_push(&out, GLIBC_LIB "/crtn.o");
    vec_push(&out, NULL);

    execv(MOLD_BIN, out.items);
    perror("nixpm-mold-cc: execv " MOLD_BIN);
    return 127;
}
