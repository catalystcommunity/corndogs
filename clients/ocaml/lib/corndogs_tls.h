/* Shared by the C, Zig, OCaml and Swift carriers. Edit clients/c/corndogs_tls.h.
 * The generation script copies this file into the standalone packages. */
#ifndef CORNDOGS_TLS_H
#define CORNDOGS_TLS_H
#include <arpa/inet.h>
#include <openssl/ssl.h>
#include <stdio.h>
#include <string.h>
#include <sys/time.h>

static inline int cd_tls_read(void *tls, void *buf, int n) {
    return SSL_read((SSL *)tls, buf, n);
}
static inline int cd_tls_write(void *tls, const void *buf, int n) {
    return SSL_write((SSL *)tls, buf, n);
}
static inline void cd_tls_free(void *tls) {
    SSL_free((SSL *)tls);
}

/* Canonical CSIL-RPC hello, id 0, tag 24 empty payload. Check the complete
 * canonical reply so a legacy $hello-ack cannot authorize a connection. */
static inline int cd_authenticate(SSL *ssl, const char *file) {
    static const unsigned char start[] =
        "\xa6\x61v\x01\x62id\x00\x62op\x66$hello\x64" "auth";
    static const unsigned char end[] =
        "\x67payload\xd8\x18\x40\x67service\x6f" "CorndogsService";
    static const unsigned char ack[] =
        "\xa5\x61v\x01\x62id\x00\x66status\x00\x67payload\xd8\x18\x40\x67variant\x6e$authenticated";
    unsigned char hello[4096] = {0}, reply[sizeof ack - 1];
    FILE *fp = fopen(file, "rb");
    if (!fp) return 0;
    size_t pos = 4;
    memcpy(hello + pos, start, sizeof start - 1);
    pos += sizeof start - 1;
    size_t n = fread(hello + pos + 2, 1, 258, fp);
    int ok = !ferror(fp);
    fclose(fp);
    while (n && (hello[pos+1+n] == '\n' || hello[pos+1+n] == '\r')) --n;
    /* The CLI emits 64 ASCII characters. Encode a one-byte CBOR text length. */
    if (ok && n >= 24 && n <= 255) {
        hello[pos++] = 0x78;
        hello[pos++] = (unsigned char)n;
        pos += n;
        memcpy(hello + pos, end, sizeof end - 1);
        pos += sizeof end - 1;
        uint32_t size = htonl((uint32_t)(pos - 4));
        memcpy(hello, &size, 4);
        ok = SSL_write(ssl, hello, (int)pos) == (int)pos;
    } else ok = 0;
    OPENSSL_cleanse(hello, sizeof hello);
    if (!ok) return 0;
    unsigned char response[4 + sizeof reply];
    for (size_t off = 0; off < sizeof response;) {
        int r = SSL_read(ssl, response + off, (int)(sizeof response - off));
        if (r <= 0) return 0;
        off += (size_t)r;
        if (off >= 4) {
            uint32_t size;
            memcpy(&size, response, 4);
            if (ntohl(size) != sizeof reply) return 0;
        }
    }
    return memcmp(response + 4, ack, sizeof reply) == 0;
}

/* The caller owns the connected socket. It must close it on any failure. */
static inline void *cd_tls_open(int fd, const char *host, const char *ca, const char *token_file) {
    SSL_CTX *ctx = SSL_CTX_new(TLS_client_method());
    if (!ctx) return NULL;
    SSL_CTX_set_verify(ctx, SSL_VERIFY_PEER, NULL);
    int roots = ca && *ca ? SSL_CTX_load_verify_locations(ctx, ca, NULL)
                          : SSL_CTX_set_default_verify_paths(ctx);
    SSL *ssl = roots && SSL_CTX_set_min_proto_version(ctx, TLS1_2_VERSION) ? SSL_new(ctx) : NULL;
    SSL_CTX_free(ctx);
    if (!ssl) return NULL;
    struct timeval timeout = {5, 0}, off = {0, 0};
    unsigned char ip[16];
    int valid = inet_pton(AF_INET, host, ip) || inet_pton(AF_INET6, host, ip)
        ? X509_VERIFY_PARAM_set1_ip_asc(SSL_get0_param(ssl), host)
        : SSL_set_tlsext_host_name(ssl, host) && SSL_set1_host(ssl, host);
    if (!valid || !SSL_set_fd(ssl, fd) ||
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof timeout) ||
        setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof timeout) ||
        SSL_connect(ssl) != 1 || SSL_get_verify_result(ssl) != X509_V_OK ||
        (token_file && !cd_authenticate(ssl, token_file))) {
        SSL_free(ssl);
        return NULL;
    }
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &off, sizeof off);
    setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &off, sizeof off);
    return ssl;
}
#endif
