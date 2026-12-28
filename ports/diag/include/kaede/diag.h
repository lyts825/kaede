// diag.h 将结构化诊断写成纯文本或 JSON。
// diag.h writes structured diagnostics as text or JSON.

#pragma once

#include <stdio.h>
#include <string.h>

// 枚举 KAEDE_DIAG_TEXT/KAEDE_DIAG_JSON 与 KAEDE_DIAG_ERROR/KAEDE_DIAG_WARNING/KAEDE_DIAG_NOTE。
// Enums KAEDE_DIAG_TEXT/KAEDE_DIAG_JSON and KAEDE_DIAG_ERROR/KAEDE_DIAG_WARNING/KAEDE_DIAG_NOTE.
typedef enum { KAEDE_DIAG_TEXT, KAEDE_DIAG_JSON } kaede_diag_format;
typedef enum { KAEDE_DIAG_ERROR, KAEDE_DIAG_WARNING, KAEDE_DIAG_NOTE } kaede_diag_level;

// 向 FILE* 输出带双引号的 JSON 字符串，转义 \、" 并将 <32 控制字符编码为 \u00xx。
// Writes a JSON-quoted byte slice escaping \, ", and control chars (\u00xx).
static inline void kaede_diag_quote(FILE *out, const char *s, size_t n) {
    fputc('"', out);
    for (size_t i = 0; i < n; ++i) {
        unsigned char c = (unsigned char)s[i];
        if (c == '\\' || c == '"') fputc('\\', out);
        if (c < 32) fprintf(out, "\\u%04x", (unsigned)c);
        else fputc(c, out);
    }
    fputc('"', out);
}

// 写入诊断记录并检查 ferror(out)。参数非法或 I/O 错误返回 -1，成功返回 0。
// Writes a diagnostic record and checks ferror(out). Returns -1 on invalid args or I/O error, 0 on
// success.
//
// Lengths are in UTF-8 bytes. Return zero on success, including for an error record.
static inline int kaede_diag_write(FILE *out, kaede_diag_format format, kaede_diag_level level,
                                 const char *code, size_t nc, const char *detail, size_t nd,
                                 const char *hint, size_t nh) {
    if (!out || !code || !nc || (!detail && nd) || (!hint && nh)) return -1;
    const char *label = level == KAEDE_DIAG_ERROR ? "error" : level == KAEDE_DIAG_WARNING ? "warning" : "note";
    if (format == KAEDE_DIAG_JSON) {
        fprintf(out, "{\"level\":\"%s\",\"code\":", label);
        kaede_diag_quote(out, code, nc);
        fputs(",\"detail\":", out);
        kaede_diag_quote(out, detail, nd);
        if (nh) {
            fputs(",\"hint\":", out);
            kaede_diag_quote(out, hint, nh);
        }
        fputc('}', out);
    } else {
        fprintf(out, "%s[", label);
        fwrite(code, 1, nc, out);
        fputs("] ", out);
        if (nd) fwrite(detail, 1, nd, out);
        if (nh) {
            fputs("\nhint: ", out);
            fwrite(hint, 1, nh, out);
        }
    }
    fputc('\n', out);
    return ferror(out) ? -1 : 0;
}

// 向 stderr 输出以 \0 结尾的字符串诊断。
// Writes a null-terminated diagnostic string to stderr.
static inline int kaede_diag_emit(kaede_diag_format format, kaede_diag_level level,
                                const char *code, const char *detail, const char *hint) {
    return kaede_diag_write(stderr, format, level, code, code ? strlen(code) : 0,
                          detail, detail ? strlen(detail) : 0, hint, hint ? strlen(hint) : 0);
}
