// version.go 集中定义 WASI 解释器运行时版本常量，供缓存策略键与软件物料清单共用。
// version.go defines the pinned WASI interpreter runtime version shared by cache policy keys and SBOM metadata.

package wasigen

// RuntimeVersion 标识构建生成器所用的解释器版本，动作键与软件物料清单共用此值。
// RuntimeVersion identifies the interpreter version used for build generators, shared by action keys and the SBOM.
const RuntimeVersion = "v1.12.0"
