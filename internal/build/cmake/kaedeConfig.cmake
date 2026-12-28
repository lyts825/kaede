# 通过 find_package(kaede CONFIG REQUIRED) 导入由 kaede 导出的 SDK 目标。
# 全局防重入，避免同一工程多次 find_package 时重复创建 IMPORTED 目标。
# Import SDK targets exported by kaede via find_package(kaede CONFIG REQUIRED).
# Use a global include guard so repeated find_package calls never recreate IMPORTED targets.
include_guard(GLOBAL)
if(CMAKE_VERSION VERSION_LESS 3.24)
  message(FATAL_ERROR "The kaede SDK bridge requires CMake 3.24 or newer")
endif()

# 向指定 IMPORTED 目标的属性追加字面量值（如包含目录、宏定义和系统库）。
# Append a literal value (include dir, define, or system library) to a property on an IMPORTED target.
function(_kaede_append_interface target property value)
  # install.json 中的宏定义和路径均为字面量数据。转义 "$<" 防止被 CMake
  # 误解释为生成器表达式，同时转义嵌入的分号避免被拆成多个列表元素。
  # Defines and paths in install.json are literal strings: escape "$<" so CMake does not parse generator expressions,
  # and escape semicolons so values are not split into multiple list items.
  string(REPLACE "$<" "$<1:$><" value "${value}")
  string(REPLACE ";" "\\;" value "${value}")
  set_property(TARGET "${target}" APPEND PROPERTY "${property}" "${value}")
endfunction()

# 解析单个导出的组件 JSON 并注册对应的全局导入目标 kaede::<package>::<name>。
# Parse one exported component JSON object and register its global imported target kaede::<package>::<name>.
function(_kaede_import_component prefix component)
  string(JSON package GET "${component}" package)
  string(JSON iface GET "${component}" interface)
  string(JSON name GET "${iface}" Name)
  string(JSON kind GET "${iface}" Kind)
  set(target "kaede::${package}::${name}")
  # 按组件类型创建对应的导入目标（staticlib 与 lib 均视为静态库）。
  # Create the matching imported target kind (both staticlib and lib map to STATIC libraries).
  if(kind STREQUAL "staticlib" OR kind STREQUAL "lib")
    add_library("${target}" STATIC IMPORTED GLOBAL)
  elseif(kind STREQUAL "sharedlib")
    add_library("${target}" SHARED IMPORTED GLOBAL)
  elseif(kind STREQUAL "header-only")
    add_library("${target}" INTERFACE IMPORTED GLOBAL)
  else()
    message(FATAL_ERROR "Unsupported kaede SDK library type '${kind}' for ${target}")
  endif()
  # 非纯头文件库需要记录实际库文件、可选的导入库（Windows DLL）以及是否使用 C++ 链接语义。
  # Non-header-only libraries record the binary path, optional import library (Windows DLLs), and C++ link language.
  if(NOT kind STREQUAL "header-only")
    string(JSON file GET "${iface}" Library)
    set_property(TARGET "${target}" PROPERTY IMPORTED_LOCATION "${prefix}/${file}")
    string(JSON implib GET "${iface}" ImportLibrary)
    if(NOT implib STREQUAL "")
      set_property(TARGET "${target}" PROPERTY IMPORTED_IMPLIB "${prefix}/${implib}")
    endif()
    string(JSON uses_cxx GET "${iface}" CXX)
    if(uses_cxx)
      set_property(TARGET "${target}" PROPERTY IMPORTED_LINK_INTERFACE_LANGUAGES CXX)
    endif()
  endif()
  # 将年份形式的 C++ 标准（如 1998/2017/2020）映射到 CMake compile feature（cxx_std_98/17/20）。
  # Map numeric C++ standard years (e.g., 1998/2017/2020) to CMake compile features (cxx_std_98/17/20).
  string(JSON standard GET "${iface}" CXXStandard)
  if(standard GREATER 0)
    if(standard LESS 2011)
      set(level 98)
    else()
      math(EXPR level "${standard} % 100")
    endif()
    set_property(TARGET "${target}" PROPERTY INTERFACE_COMPILE_FEATURES "cxx_std_${level}")
  endif()
  # 依次映射接口包含目录、编译宏、系统库以及公共/私有依赖目标。
  # Map interface include directories, compile definitions, system libraries, and public/private dependencies.
  foreach(key IN ITEMS IncludeDirs Defines SystemLibraries Public Private)
    string(JSON type TYPE "${iface}" "${key}")
    if(NOT type STREQUAL "ARRAY")
      continue()
    endif()
    string(JSON count LENGTH "${iface}" "${key}")
    set(i 0)
    while(i LESS count)
      string(JSON item GET "${iface}" "${key}" ${i})
      if(key STREQUAL "IncludeDirs")
        _kaede_append_interface("${target}" INTERFACE_INCLUDE_DIRECTORIES "${prefix}/${item}")
      elseif(key STREQUAL "Defines")
        _kaede_append_interface("${target}" INTERFACE_COMPILE_DEFINITIONS "${item}")
      elseif(key STREQUAL "SystemLibraries")
        _kaede_append_interface("${target}" INTERFACE_LINK_LIBRARIES "${item}")
      # 共享库自身的私有依赖已在链接阶段封装进动态库，仅向外传递公共依赖；
      # 静态库和纯头文件库仍需把私有依赖以 LINK_ONLY 形式传递给最终链接方。
      # Shared libraries already linked their private deps internally so propagate only public deps;
      # static and header-only targets still pass private deps as LINK_ONLY to the final linker.
      elseif(key STREQUAL "Public" OR NOT kind STREQUAL "sharedlib")
        string(JSON dep_pkg GET "${item}" Package)
        string(JSON dep_target GET "${item}" Target)
        set(link "kaede::${dep_pkg}::${dep_target}")
        # 若依赖要求整包链接（如注册静态构造器），使用 WHOLE_ARCHIVE 包装。
        # Wrap with WHOLE_ARCHIVE when the dependency requires all object files (e.g., static constructors).
        string(JSON whole ERROR_VARIABLE no_whole GET "${item}" WholeArchive)
        if(NOT no_whole AND whole)
          set(link "$<LINK_LIBRARY:WHOLE_ARCHIVE,${link}>")
        endif()
        # 私有依赖仅参与链接阶段，不向消费方传播头文件和宏等使用要求。
        # Private dependencies participate only at link time without propagating headers or defines to consumers.
        if(key STREQUAL "Private")
          set(link "$<LINK_ONLY:${link}>")
        endif()
        set_property(TARGET "${target}" APPEND PROPERTY INTERFACE_LINK_LIBRARIES "${link}")
      endif()
      math(EXPR i "${i}+1")
    endwhile()
  endforeach()
endfunction()

# 从当前文件所在的 lib/cmake/kaede 目录向上反推 SDK 根目录，并读取 install.json 导入全部组件。
# Derive the SDK root prefix from lib/cmake/kaede and read share/kaede/install.json to import all components.
function(_kaede_import_sdk)
  get_filename_component(prefix "${CMAKE_CURRENT_LIST_DIR}/../../.." ABSOLUTE)
  file(READ "${prefix}/share/kaede/install.json" manifest)
  # 仅接受当前桥接脚本支持的清单格式版本 1。
  # Accept only SDK manifest format version 1 supported by this bridge script.
  string(JSON format GET "${manifest}" format)
  if(NOT format EQUAL 1)
    message(FATAL_ERROR "Unsupported kaede SDK manifest format ${format}")
  endif()
  string(JSON count LENGTH "${manifest}" components)
  set(i 0)
  while(i LESS count)
    string(JSON component GET "${manifest}" components ${i})
    _kaede_import_component("${prefix}" "${component}")
    math(EXPR i "${i}+1")
  endwhile()
endfunction()

_kaede_import_sdk()
