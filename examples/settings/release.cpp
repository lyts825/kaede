// /// kaede
// dependencies = ["kaede/project", "kaede/diag"]
// ///
// 单文件宿主脚本示例：校验锁文件后，按指定环境打包 settings 应用并逐行输出产物路径。
// Single-file host script example: verifies the lockfile, bundles the settings app for the target environment, and prints artifact paths.
#include <kaede/diag.hpp>
#include <kaede/project.hpp>
#include <cstdio>

// main 打开当前工程，执行锁文件校验并打包 settings 应用，最后逐行输出生成产物路径。
// Opens the current project, runs lockfile verification, bundles the settings app, and outputs each product path.
int main(int argc, char** argv) {
    // 打开当前工作目录对应的 kaede 工程句柄。
    // Open the kaede project handle rooted at the current working directory.
    auto project = kaede::project::open(".");
    if (!project) return kaede::diag::error("OPEN_FAILED").message(project.info().err).exit(1);
    // 打包前先离线核对 kaede.toml 与 kaede.lock 是否一致。
    // Check offline that kaede.toml and kaede.lock are consistent before bundling.
    auto lock = project.lock_check();
    if (!lock) return kaede::diag::error("LOCK_FAILED").message(lock.err).exit(1);
    // 默认构建并打包 ci 环境，也可通过第一个命令行参数覆盖环境名。
    // Bundle the "ci" environment by default, or override it with the first CLI argument.
    const std::string environment = argc > 1 ? argv[1] : "ci";
    auto bundle = project.bundle(environment, "settings");
    if (!bundle) return kaede::diag::error("BUNDLE_FAILED").message(bundle.err).exit(1);
    // 逐行输出打包生成的产物路径。
    // Print the file path of each generated bundle product.
    for (auto& product : bundle.data["products"])
        std::puts(product.value("path", "").c_str());
}
