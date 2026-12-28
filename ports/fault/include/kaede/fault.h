// fault.h 定义跨 C 接口传递的固定布局状态值。
// fault.h defines a fixed-layout status value for C interfaces.

#ifndef KAEDE_FAULT_H
#define KAEDE_FAULT_H

#include <stdint.h>

/* ABI 1. Pass by pointer at C and DLL boundaries. Domain zero with all
   other fields zero means success. Domain IDs are assigned by the API owner. */
// ABI 1 固定布局状态结构体，包含 int64_t code、uint32_t domain、int32_t native（并 typedef 为
// kaede_fault_status）。域 ID 由 API 所有者分配，0 为成功保留值。
// Fixed-layout C ABI v1 status struct (code, domain, native).
typedef struct kaede_fault_status_v1 {
    int64_t code;
    uint32_t domain;
    int32_t native;
} kaede_fault_status_v1;

typedef kaede_fault_status_v1 kaede_fault_status;

// 构造全零成功状态 {0, 0, 0}，确保所有字段显式初始化无未定义垃圾值。
// Returns canonical all-zero success status {0, 0, 0}.
static inline kaede_fault_status kaede_fault_ok(void) {
    const kaede_fault_status value = {0, 0, 0};
    return value;
}

// 判断状态是否成功。要求 domain、code、native 三个字段同时为 0，防止脏状态被误判为成功。
// Checks that domain, code, and native are all zero.
static inline int kaede_fault_is_ok(kaede_fault_status status) {
    return status.domain == 0 && status.code == 0 && status.native == 0;
}

#endif
