// checkout 示例演示 kaede::fault 的自定义错误域、错误上下文、错误码恢复和 JSON 诊断输出。
// checkout example demonstrates kaede::fault custom error domains, contextual errors, recovery, and JSON diagnostics.
#include <kaede/decimal.hpp>
#include <kaede/fault.hpp>
#include <kaede/fault_diag.hpp>
#include <kaede/fault_result.hpp>
#include <cstdio>

// checkout_errc 定义结算流程专用的领域错误码。
// Defines domain-specific error codes for the checkout workflow.
enum class checkout_errc { missing_discount = 1, invalid_amount, excessive_discount };

// 将 checkout_errc 注册到 kaede::fault 错误域体系中，id 需保持跨模块唯一。
// Registers checkout_errc with the kaede::fault error domain system; id must be unique across modules.
template<> struct kaede::fault::domain<checkout_errc> {
    static constexpr std::uint32_t id = 0x43484b01;
    static constexpr std::string_view name = "checkout";
};

// money 采用固定两位小数的十进制表示（内部单位为分），避免浮点舍入误差。
// Fixed two-decimal-place representation (stored in cents) to avoid floating-point rounding errors.
using money = kaede::decimal::fixed<2>;
// amount 表示可能失败并携带 checkout_errc 的金额解析结果。
// Outcome alias representing a parsed money amount or a checkout_errc failure.
using amount = kaede::outcome<money, checkout_errc>;

// parse_amount 解析并校验非负金额参数，失败时保留原始解析原因并附带字段上下文。
// Parses and validates a non-negative monetary argument, preserving the root cause and field context on failure.
amount parse_amount(const char* field, const char* input) {
    // 空指针仅出现在未传入可选折扣参数的场景。
    // Null pointer occurs only when the optional discount argument is omitted.
    if (!input) return kaede::fail(checkout_errc::missing_discount);
    auto value = kaede::fault::from_result(money::parse(input));
    if (!value) {
        return KAEDE_FAIL(checkout_errc::invalid_amount)
            .context("Expected an exact amount in cents").field("argument", field)
            .cause(value.error());
    }
    // 拒绝负金额输入，并附带具体参数名便于诊断定位。
    // Reject negative amounts and attach the argument name for clearer diagnostics.
    if (value->units() < 0) {
        return KAEDE_FAIL(checkout_errc::invalid_amount)
            .context("Amount must be nonnegative").field("argument", field);
    }
    return *value;
}

// total 计算折后应付金额。缺少折扣时恢复为零折扣，同时把减法溢出等通用错误保留在返回类型中。
// Computes the net total after discount, recovering missing_discount to zero while propagating generic kaede::errc failures.
kaede::outcome<money, checkout_errc, kaede::errc> total(const char* price, const char* discount) {
    KAEDE_TRY(base, parse_amount("price", price));
    // 未提供折扣参数时回退为零金额（无折扣）。
    // Fall back to zero money (no discount) when the discount argument is missing.
    KAEDE_TRY(off, parse_amount("discount", discount)
        .recover<checkout_errc::missing_discount>([] { return money{}; }));
    // 业务约束：折扣不得大于商品原价。
    // Business rule: discount must not exceed the base price.
    if (off.units() > base.units())
        return KAEDE_FAIL(checkout_errc::excessive_discount).context("Discount exceeds price");
    // 执行定点减法并转换潜在溢出等通用错误。
    // Perform fixed-point subtraction and adapt any generic errors such as overflow.
    KAEDE_TRY(due, kaede::fault::from_result(base.subtract(off)));
    return due;
}

// main 接收原价和可选折扣，错误统一以 JSON 诊断输出并返回退出码 2。
// Entry point accepting price and optional discount; emits JSON diagnostics with exit code 2 on any error.
int main(int argc, char** argv) {
    if (argc != 2 && argc != 3)
        return kaede::diag::error("USAGE").message("checkout PRICE [DISCOUNT]").json().exit(2);
    auto due = total(argv[1], argc == 3 ? argv[2] : nullptr);
    if (!due) return kaede::fault::diagnostic(due.error(), "CHECKOUT").json().exit(2);
    std::printf("total=%s\n", due->str().c_str());
}
