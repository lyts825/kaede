// task.hpp 以有界工作线程池执行并行循环、调用组和映射。
// task.hpp runs parallel loops, groups of callables, and maps through a bounded worker pool.

#pragma once

#include <kaede/task.h>
#include <kaede/result.hpp>
#include <algorithm>
#include <array>
#include <atomic>
#include <exception>
#include <functional>
#include <memory>
#include <type_traits>
#include <vector>
#ifndef __wasi__
#include <condition_variable>
#include <mutex>
#include <thread>
#endif

namespace kaede::task {
namespace detail {

// 跨线程异常摆渡槽：启用异常时保存 std::exception_ptr 并在汇合点重抛。无异常编译时为零开销空实现。
// Cross-thread exception carrier (no-op when exceptions are disabled).
struct failure {
#ifdef __cpp_exceptions
    std::exception_ptr error;
    // 在 try/catch(...) 中运行 f 并捕获当前异常至 error。
    // Runs f and captures any exception into error.
    template<class F> void call(F&& f) noexcept {
        try { f(); } catch (...) { error = std::current_exception(); }
    }
    // 若已捕获异常则调用 std::rethrow_exception(error)。
    // Rethrows stored exception if present.
    void check() const { if (error) std::rethrow_exception(error); }
#else
    // 直接调用 f()。
    // Direct call wrapper.
    template<class F> void call(F&& f) noexcept { f(); }
    void check() const noexcept {}
#endif
};

// A bounded team shares the loop with the caller. WASI workers are returned
// to the VM at the end of each loop so other libraries can use the quota.
inline constexpr size_t max_workers = 7;
#ifndef __wasi__
// 有界常驻线程池，使用代数计数器 generation_ 与 ready_/done_ 条件变量同步批次任务。
// Bounded reusable worker pool synchronized via generation counter.
class pool {
    std::array<kaede_task, max_workers> workers_{};
    size_t count_ = 0, pending_ = 0, generation_ = 0;
    std::mutex admission_, lock_;
    std::condition_variable ready_, done_;
    kaede_task_fn run_ = nullptr;
    void* arg_ = nullptr;
    bool stopping_ = false;

    // 工作线程主循环：等待新代数或停止信号，解锁执行 run_(arg_)，完成时原子递减 pending_
    // 并通知主线程。
    // Worker loop waiting on generation_ or stopping_ and signaling completion.
    static void worker(void* arg) {
        auto& p = *static_cast<pool*>(arg);
        size_t previous = 0;
        std::unique_lock<std::mutex> lock(p.lock_);
        for (;;) {
            p.ready_.wait(lock, [&] { return p.stopping_ || previous != p.generation_; });
            if (p.stopping_) return;
            previous = p.generation_;
            lock.unlock();
            p.run_(p.arg_);
            lock.lock();
            if (--p.pending_ == 0) p.done_.notify_one();
        }
    }
public:
    // 置 stopping_ = true、唤醒全部线程并逐一 kaede_task_join。
    // Signals shutdown, wakes all workers, and joins them.
    ~pool() {
        {
            std::lock_guard<std::mutex> lock(lock_);
            stopping_ = true;
        }
        ready_.notify_all();
        for (size_t i = 0; i < count_; ++i) kaede_task_join(&workers_[i]);
    }

    // 若当前线程已在循环内（participating）或池忙（!admission），立即内联执行防死锁。
    // 否则按硬件并发数按需扩容线程并分派，调用线程同步参与执行后等待 pending_ == 0。
    // Dispatches batch to pool or runs inline on recursion/contention. Caller participates and
    // waits for completion.
    void run(size_t n, kaede_task_fn fn, void* arg) {
        // Another loop or a nested call must not wait for its own workers.
        static thread_local bool participating = false;
        if (participating) return fn(arg);
        std::unique_lock<std::mutex> admission(admission_, std::try_to_lock);
        if (!admission) return fn(arg);
        const size_t limit = std::min<size_t>(max_workers, std::max(1u, std::thread::hardware_concurrency()) - 1);
        {
            std::lock_guard<std::mutex> lock(lock_);
            while (count_ < limit && count_ < n - 1) {
                if (kaede_task_try_start(&workers_[count_], worker, this)) break;
                ++count_;
            }
            pending_ = count_;
            run_ = fn;
            arg_ = arg;
            ++generation_;
        }
        ready_.notify_all();
        participating = true;
        fn(arg);
        participating = false;
        std::unique_lock<std::mutex> lock(lock_);
        done_.wait(lock, [&] { return pending_ == 0; });
    }
};

// 函数级静态单例，延迟初始化进程级共享 Native 线程池。
// Lazily initialized process-wide native pool singleton.
inline pool& native_pool() {
    static pool workers;
    return workers;
}
#endif

// 平台调度策略分发：Native 复用 native_pool()。WASI atomics 临时创建并回收线程。单线程 WASI
// 直接调用 fn()。
// Platform dispatcher for parallel teams (reuse / ephemeral / inline).
template<class F>
void team(size_t count, F& fn) {
    auto call = [](void* p) { (*static_cast<F*>(p))(); };
#if !defined(__wasi__)
    native_pool().run(count, call, &fn);
#elif defined(__wasm_atomics__)
    std::array<kaede_task, max_workers> workers{};
    size_t started = 0;
    while (started < workers.size() && started < count - 1) {
        if (kaede_task_try_start(&workers[started], call, &fn)) break;
        ++started;
    }
    fn();
    for (size_t i = 0; i < started; ++i) kaede_task_join(&workers[i]);
#else
    (void)count;
    (void)call;
    fn();
#endif
}

// job 共享控制块基类，包含 kaede_task worker 与 failure failed 及虚执行接口。
// Base async state owning the kaede_task and exception slot.
struct state {
    kaede_task worker{};
    failure failed;
    virtual ~state() = default;
    virtual void execute() = 0;
    // 静态线程入口，在 state::failed.call 保护下调用 s.execute()。
    // Static trampoline executing state::execute() under failure::call.
    static void run(void* p) {
        auto& s = *static_cast<state*>(p);
        s.failed.call([&] { s.execute(); });
    }
};

// 类型擦除的可调用任务具体子类，持有按值移动的回调 F callback。
// Concrete state storing a decayed callable F.
template<class F>
struct operation final : state {
    F callback;
    // 移动保存回调。
    // Moves callback into operation.
    explicit operation(F f) : callback(std::move(f)) {}
    // 调用 callback()。
    // Invokes callback().
    void execute() override { callback(); }
};

} // namespace detail

// 仅可移动的后台任务句柄，析构自动 join 确保无悬垂后台线程。
// Move-only task handle that joins automatically on destruction.
class job {
    std::unique_ptr<detail::state> state_;
public:
    // 接管已启动任务的控制块。
    // Takes ownership of a launched task state.
    explicit job(std::unique_ptr<detail::state> state) : state_(std::move(state)) {}
    job(job&&) noexcept = default;
    // 若仍持有 state_，调用 kaede_task_join 等待线程结束（不抛异常）。
    // Joins worker thread if owned without throwing.
    ~job() { if (state_) kaede_task_join(&state_->worker); }
    // 阻塞等待任务完成并调用 state_->failed.check() 重抛任务异常。
    // Joins worker and rethrows any captured exception.
    void wait() {
        if (state_) {
            kaede_task_join(&state_->worker);
            state_->failed.check();
        }
    }
};

// 严格异步提交：创建线程失败时返回 {errc::no_worker, rc} 而不内联执行回调。
// Spawns an async job or fails with errc::no_worker without inline fallback.
template<class F>
result<job> try_submit(F&& callback) {
    std::unique_ptr<detail::state> s =
        std::make_unique<detail::operation<std::decay_t<F>>>(std::forward<F>(callback));
    int rc = kaede_task_try_start(&s->worker, detail::state::run, s.get());
    if (rc) return {errc::no_worker, rc};
    return job(std::move(s));
}

// 尽力而为提交：无法创建线程时直接同步执行回调并返回已完成 job。
// Spawns an async job, falling back to inline execution if needed.
template<class F>
job submit(F&& callback) {
    std::unique_ptr<detail::state> s =
        std::make_unique<detail::operation<std::decay_t<F>>>(std::forward<F>(callback));
    kaede_task_start(&s->worker, detail::state::run, s.get());
    return job(std::move(s));
}

// 对整型半开区间 [first, last) 执行基于原子 CAS 索引抢占的动态负载均衡并行循环。首个异常触发
// stopped 标志并令 next 跳至 end 快速收敛后在调用线程重抛。
// Dynamic load-balanced parallel loop using atomic CAS cursor. First exception halts further
// iterations and is rethrown after join.
template<class A, class B, class F>
void parallel_for(A first, B last, F&& fn) {
    using I = std::common_type_t<A, B>;
    static_assert(std::is_integral_v<I> && !std::is_same_v<I, bool>);
    const I begin = first, end = last;
    if (end <= begin) return;
#if defined(__wasi__) && !defined(__wasm_atomics__)
    for (I i = begin; i != end; ++i) fn(i);
#else
    using U = std::make_unsigned_t<I>;
    const U count = static_cast<U>(end) - static_cast<U>(begin);
    if (count == 1) { fn(begin); return; }
    std::atomic<I> next{begin};
#ifdef __cpp_exceptions
    std::atomic_flag stopped = ATOMIC_FLAG_INIT;
#endif
    detail::failure failed;
    auto work = [&] {
        I i = next.load(std::memory_order_relaxed);
        while (i < end) {
            if (!next.compare_exchange_weak(i, static_cast<I>(i + 1), std::memory_order_relaxed))
                continue;
#ifdef __cpp_exceptions
            try {
#endif
                fn(i);
#ifdef __cpp_exceptions
            } catch (...) {
                if (!stopped.test_and_set()) {
                    failed.error = std::current_exception();
                    next.store(end);
                }
                return;
            }
#endif
            ++i;
        }
    };
    detail::team(std::min<U>(count, detail::max_workers + 1), work);
    failed.check();
#endif
}

// 将多个可调用对象打包为 std::array<std::function<void()>> 并交由 parallel_for 并行执行至全部完成。
// Runs multiple callables concurrently via parallel_for.
template<class... F>
void invoke(F&&... functions) {
    std::array<std::function<void()>, sizeof...(F)> calls{std::ref(functions)...};
    parallel_for(size_t(0), calls.size(), [&](size_t i) { calls[i](); });
}

// 并行映射：预分配 std::vector<std::optional<T>> 按索引无锁原地构造结果，汇合后按序移入
// std::vector<T> 返回。
// Parallel map writing results into per-index optional<T> slots without locking.
template<class Range, class F>
auto map(const Range& data, F&& fn) {
    using T = std::decay_t<decltype(fn(data[0]))>;
    std::vector<std::optional<T>> slots(data.size());
    parallel_for(size_t(0), slots.size(), [&](size_t i) { slots[i].emplace(fn(data[i])); });
    std::vector<T> values;
    values.reserve(slots.size());
    for (auto& item : slots) values.push_back(std::move(*item));
    return values;
}

} // namespace kaede::task
