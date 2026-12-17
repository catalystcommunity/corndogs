#if CORNDOGS_BUILD_TLS
#include "corndogs_tls.h"
#include <caml/mlvalues.h>
#include <caml/memory.h>
#include <caml/alloc.h>
#include <caml/custom.h>
#include <caml/fail.h>
#include <caml/threads.h>
#include <stdlib.h>

#define SESSION(v) (*(void **)Data_custom_val(v))
static void dispose(value v) {
    cd_tls_free(SESSION(v));
    SESSION(v) = NULL;
}
static struct custom_operations ops = {
    .identifier = "corndogs.tls",
    .finalize = dispose,
};
CAMLprim value corndogs_tls_open(value fd, value host, value ca, value token) {
    CAMLparam4(fd, host, ca, token);
    CAMLlocal1(v);
    v = caml_alloc_custom(&ops, sizeof(void *), 0, 1);
    SESSION(v) = NULL;
    char *h = strdup(String_val(host)), *c = strdup(String_val(ca)), *t = strdup(String_val(token));
    int sock = Int_val(fd);
    caml_enter_blocking_section();
    void *ssl = h && c && t ? cd_tls_open(sock, h, c, t) : NULL;
    free(h); free(c); free(t);
    caml_leave_blocking_section();
    if (!ssl) caml_failwith("TLS or authentication failed");
    SESSION(v) = ssl;
    CAMLreturn(v);
}
CAMLprim value corndogs_tls_close(value v) {
    dispose(v);
    return Val_unit;
}
CAMLprim value corndogs_tls_io(value v, value b, value off, value len, value writing) {
    CAMLparam5(v, b, off, len, writing);
    long start = Long_val(off), n = Long_val(len);
    if (start < 0 || n < 0 || start > (long)caml_string_length(b) - n || !SESSION(v))
        caml_invalid_argument("TLS buffer");
    unsigned char buf[16384];
    if (n > (long)sizeof buf) n = sizeof buf;
    void *ssl = SESSION(v);
    if (Bool_val(writing)) memcpy(buf, Bytes_val(b) + start, n);
    caml_enter_blocking_section();
    int r = Bool_val(writing) ? cd_tls_write(ssl, buf, n) : cd_tls_read(ssl, buf, n);
    caml_leave_blocking_section();
    if (r <= 0) caml_failwith("TLS connection closed");
    if (!Bool_val(writing)) memcpy(Bytes_val(b) + start, buf, r);
    CAMLreturn(Val_int(r));
}

#else
#include <caml/mlvalues.h>
#include <caml/fail.h>
CAMLprim value corndogs_tls_open(value fd, value host, value ca, value token) {
    caml_failwith("Build with CORNDOGS_BUILD_TLS=1 for TLS");
}
CAMLprim value corndogs_tls_close(value v) { return Val_unit; }
CAMLprim value corndogs_tls_io(value v, value b, value off, value len, value writing) {
    caml_failwith("TLS unavailable");
}
#endif
