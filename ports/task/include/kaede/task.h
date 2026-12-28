// task.h 通过 C 接口启动并回收当前平台支持的工作线程。
// task.h starts and joins worker threads on supported platforms through a C API.

#pragma once

#include <errno.h>
#ifdef _WIN32
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#include <process.h>
#elif !defined(__wasi__) || defined(__wasm_atomics__)
#include <pthread.h>
#endif

typedef void (*kaede_task_fn)(void *);

// 线程描述符（fn, arg, running 及平台 HANDLE/pthread_t）。调用方须在 join
// 完成前保持结构体与参数地址不变且存活。
// Task descriptor that must remain stationary and alive until kaede_task_join.
//
// Keep the descriptor and argument alive and stationary through join.
typedef struct kaede_task {
    kaede_task_fn fn;
    void *arg;
    int running;
#ifdef _WIN32
    HANDLE handle;
#elif !defined(__wasi__) || defined(__wasm_atomics__)
    pthread_t handle;
#endif
} kaede_task;

#ifdef _WIN32
// _beginthreadex 兼容入口跳板，调用 t->fn(t->arg) 并返回 0。
// Thread entry trampoline invoking t->fn(t->arg).
static inline unsigned __stdcall kaede_task_entry(void *p) {
#else
// pthread_create 兼容入口跳板。
// Pthread entry trampoline invoking t->fn(t->arg).
static inline void *kaede_task_entry(void *p) {
#endif
    kaede_task *t = (kaede_task *)p;
    t->fn(t->arg);
    return 0;
}

// 尝试创建后台线程。无法创建时不执行 fn 并返回非零错误码（如 EAGAIN 或 pthread_create 错误码）。
// Attempts to spawn a worker thread without fallback execution on failure.
//
// Return an error without calling fn if no worker could be created.
static inline int kaede_task_try_start(kaede_task *t, kaede_task_fn fn, void *arg) {
    t->fn = fn;
    t->arg = arg;
    t->running = 0;
#ifdef _WIN32
    t->handle = (HANDLE)_beginthreadex(NULL, 0, kaede_task_entry, t, 0, NULL);
    if (!t->handle) return EAGAIN;
#elif !defined(__wasi__) || defined(__wasm_atomics__)
    int rc = pthread_create(&t->handle, NULL, kaede_task_entry, t);
    if (rc) return rc;
#else
    return EAGAIN;
#endif
    t->running = 1;
    return 0;
}

// 尽力而为启动线程。若 kaede_task_try_start 失败则直接在当前线程同步调用 fn(arg)。
// Starts a worker thread or runs fn(arg) inline if creation fails.
static inline void kaede_task_start(kaede_task *t, kaede_task_fn fn, void *arg) {
    if (kaede_task_try_start(t, fn, arg)) fn(arg);
}

// 幂等等待并释放句柄（仅当 t->running 非零时等待并清零）。
// Idempotently joins the thread and closes its handle.
static inline void kaede_task_join(kaede_task *t) {
    if (!t->running) return;
#ifdef _WIN32
    WaitForSingleObject(t->handle, INFINITE);
    CloseHandle(t->handle);
#elif !defined(__wasi__) || defined(__wasm_atomics__)
    pthread_join(t->handle, NULL);
#endif
    t->running = 0;
}
