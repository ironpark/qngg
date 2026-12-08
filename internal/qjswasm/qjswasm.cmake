macro(add_static_if_needed target)
    if(QJS_BUILD_CLI_STATIC OR MINGW)
        target_link_options(${target} PRIVATE -static)
        if(MINGW)
            target_link_options(${target} PRIVATE -static-libgcc)
        endif()
    endif()
endmacro()

if(CMAKE_SYSTEM_NAME STREQUAL "WASI")
    add_compile_definitions(
        _WASI_EMULATED_PROCESS_CLOCKS
        _WASI_EMULATED_SIGNAL
    )
    add_link_options(
        -lwasi-emulated-process-clocks
        -lwasi-emulated-signal
    )
endif()

# Build settings for every target, so they come before any target is
# defined: directory-scoped settings (add_compile_options, add_link_options,
# CMAKE_INTERPROCEDURAL_OPTIMIZATION) only apply to targets created after
# them, and this file is included before QuickJS's CMakeLists.txt defines
# the qjs library, but defines qjswasm itself.
set(CMAKE_BUILD_TYPE "Release" CACHE STRING "" FORCE)
set(CMAKE_INTERPROCEDURAL_OPTIMIZATION ON)  # enables -flto for clang/wasm-ld

# -O2 avoids over-inlining in QuickJS's large JS_CallInternal interpreter loop,
# improving Cranelift register allocation and I-cache density while shrinking
# the binary; -msimd128 enables Wasm 2.0 SIMD instructions supported by Wasmtime.
# The link takes -O3 from CMAKE_C_FLAGS_RELEASE; the LTO optimization level
# does not change the module. Linear memory starts at the size the linker
# needs: a larger --initial-memory would only make every Snapshot larger.
add_compile_options(-O2 -msimd128 -DNDEBUG)

# Optional debug flag for runtime address randomization
option(QJS_DEBUG_RUNTIME_ADDRESS "Enable runtime address randomization debugging" OFF)
if(QJS_DEBUG_RUNTIME_ADDRESS)
    add_compile_definitions(QJS_DEBUG_RUNTIME_ADDRESS)
endif()

if(NOT CMAKE_SYSTEM_NAME STREQUAL "WASI")
    list(APPEND qjs_libs ${CMAKE_THREAD_LIBS_INIT})
endif()

# The qjs library compiles a copy of quickjs.c with the patches in
# internal/qjswasm/patches applied, so the submodule stays at its upstream commit.
set(QJSWASM_DIR ${CMAKE_CURRENT_LIST_DIR})
set(QJSWASM_PATCH_DIR ${CMAKE_CURRENT_LIST_DIR}/patches)
function(qjswasm_patch_quickjs)
    set(dir ${CMAKE_BINARY_DIR}/patched)
    file(MAKE_DIRECTORY ${dir})
    configure_file(${CMAKE_SOURCE_DIR}/quickjs.c ${dir}/quickjs.c COPYONLY)
    file(GLOB patches ${QJSWASM_PATCH_DIR}/*.patch)
    list(SORT patches)
    foreach(patch IN LISTS patches)
        # The ceiling keeps git from finding the submodule's repository, so
        # it applies the patch to the copy like patch(1) would.
        execute_process(
            COMMAND ${CMAKE_COMMAND} -E env GIT_CEILING_DIRECTORIES=${CMAKE_BINARY_DIR}
                    git apply ${patch}
            WORKING_DIRECTORY ${dir}
            RESULT_VARIABLE failed)
        if(failed)
            message(FATAL_ERROR "cannot apply ${patch} to quickjs.c")
        endif()
    endforeach()
    set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS ${patches})
    get_target_property(sources qjs SOURCES)
    list(TRANSFORM sources REPLACE "^quickjs\\.c$" ${dir}/quickjs.c)
    set_target_properties(qjs PROPERTIES SOURCES "${sources}")
    target_include_directories(qjs PRIVATE ${QJSWASM_DIR})
endfunction()
# The qjs target is defined after this file is included.
cmake_language(DEFER CALL qjswasm_patch_quickjs)

add_executable(qjswasm
    # gen/repl.c
    # gen/standalone.c
    ../eval.c
    ../helpers.c
    ../loop.c
    ../proxy.c
    ../qjs.c
)

# loop.c compiles quickjs-libc.c into the module, which must therefore be
# built with QJS_BUILD_LIBC off, and with the definitions libqjs uses.
if(QJS_BUILD_LIBC)
    message(FATAL_ERROR "qjswasm builds quickjs-libc itself: configure with -DQJS_BUILD_LIBC=OFF")
endif()
set_source_files_properties(../loop.c PROPERTIES COMPILE_DEFINITIONS _GNU_SOURCE)

add_static_if_needed(qjswasm)

set_target_properties(qjswasm PROPERTIES
    OUTPUT_NAME "qjswasm"
)

target_link_options(qjswasm PRIVATE
    "LINKER:--export-table"
    "LINKER:--growable-table"
    "LINKER:--export=malloc"
    "LINKER:--export=free"
    "LINKER:--export=qjs_std_await"
    "LINKER:--export=JS_NewPromiseCapability"
    "LINKER:--export=New_QJS"
    "LINKER:--export=QJS_Configure"
    "LINKER:--export=QJS_PrepareSnapshot"
    "LINKER:--export=QJS_GetInterruptFlag"
    "LINKER:--export=QJS_GetInterruptCounter"
    "LINKER:--export=QJS_Flush"
    "LINKER:--export=QJS_Free"
    "LINKER:--export=QJS_GetContext"
    "LINKER:--export=QJS_FreeValue"
    "LINKER:--export=QJS_CloneValue"
    "LINKER:--export=JS_GetGlobalObject"
    "LINKER:--export=JS_GetException"
    "LINKER:--export=JS_HasException"
    "LINKER:--export=JS_Throw"
    "LINKER:--export=JS_FreeAtom"
    "LINKER:--export=JS_AtomToValue"
    "LINKER:--export=JS_FreeCString"
    "LINKER:--export=JS_GetProperty"
    "LINKER:--export=JS_ToBool"
    "LINKER:--export=QJS_Eval"
    "LINKER:--export=QJS_EvalLoaded"
    "LINKER:--export=JS_EvalFunction"
    "LINKER:--export=QJS_Load"
    "LINKER:--export=QJS_Compile"
    "LINKER:--export=QJS_ToStringBuf"
    "LINKER:--export=QJS_AtomToStringBuf"
    "LINKER:--export=QJS_JSONStringifyBuf"
    "LINKER:--export=QJS_GetArrayBuffer"
    "LINKER:--export=QJS_GetTypedArrayBytes"
    "LINKER:--export=QJS_GetTypedArrayInfo"
    "LINKER:--export=QJS_GetOwnPropertyAtoms"
    "LINKER:--export=QJS_GetOwnKeysBuf"
    "LINKER:--export=QJS_GetErrorInfoBuf"
    "LINKER:--export=QJS_InvokeLen"
    "LINKER:--export=QJS_RunGC"
    "LINKER:--export=QJS_MemoryUsage"
    "LINKER:--export=QJS_FreeAtoms"
    "LINKER:--export=QJS_GetOwnEntries"
    "LINKER:--export=QJS_GetArrayItems"
    "LINKER:--export=QJS_FreeValues"
    "LINKER:--export=QJS_NewObjectFrom"
    "LINKER:--export=js_free"
    "LINKER:--export=QJS_GetPropertyLen"
    "LINKER:--export=QJS_SetPropertyLen"
    "LINKER:--export=QJS_HasPropertyLen"
    "LINKER:--export=QJS_DeletePropertyLen"
    "LINKER:--export=QJS_GetPropertyValue"
    "LINKER:--export=QJS_SetPropertyValue"
    "LINKER:--export=JS_GetPropertyUint32"
    "LINKER:--export=QJS_SetPropertyUint32"
    "LINKER:--export=QJS_ToInt64"
    "LINKER:--export=QJS_ToInt32"
    "LINKER:--export=QJS_ToUint32"
    "LINKER:--export=QJS_ToFloat64"
    "LINKER:--export=QJS_ToEpochTime"
    "LINKER:--export=JS_NewStringLen"
    "LINKER:--export=JS_NewObject"
    "LINKER:--export=JS_NewArray"
    "LINKER:--export=JS_NewDate"
    "LINKER:--export=JS_NewError"
    "LINKER:--export=JS_NewBigInt64"
    "LINKER:--export=JS_NewBigUint64"
    "LINKER:--export=JS_NewArrayBufferCopy"
    "LINKER:--export=QJS_ParseJSON"
    "LINKER:--export=QJS_NewBigIntDecimal"
    "LINKER:--export=JS_Call"
    "LINKER:--export=JS_CallConstructor"
    "LINKER:--export=QJS_NewGlobal"
    "LINKER:--export=QJS_NewGoFunction"
    "LINKER:--export=QJS_NewProxyValue"
    "LINKER:--export=QJS_GetProxyID"
    "LINKER:--export=QJS_GetKind"
    "LINKER:--export=QJS_GetABIOffsets"
    "LINKER:--export=QJS_BindAOTSlot"
    "LINKER:--export=QJS_UnbindAOT"
    "LINKER:--export=QJS_UnbindAllAOT"
    "LINKER:--export=QJS_CountActiveAOT"
    "LINKER:--export=QJS_GetFunctionBytecode"
    "LINKER:--export=QJS_BindAOTByPtr"
    "LINKER:--export=QJS_GetBytecodeCpoolCount"
    "LINKER:--export=QJS_GetBytecodeCpool"
    "LINKER:--export=QJS_WriteBytecode"
    "LINKER:--export=qjs_rt_dup_value"
    "LINKER:--export=qjs_rt_free_value"
    "LINKER:--export=qjs_rt_check_stack"
    "LINKER:--export=qjs_rt_poll_interrupt"
    "LINKER:--export=qjs_rt_add"
    "LINKER:--export=qjs_rt_call"
    "LINKER:--export=qjs_rt_throw"
    "LINKER:--export=qjs_rt_catch_exception"
)

# The C stack lives at the start of linear memory, below the data, so that
# overflowing it traps on an out-of-bounds access instead of overwriting
# static data. QuickJS's stack check is kept within it: qjs.c limits
# JS_SetMaxStackSize to the region between the linker-defined __stack_low
# and __stack_high. These are target options because add_link_options only
# applies to targets created after it.
set(QJSWASM_STACK_SIZE 262144 CACHE STRING "Size in bytes of the C stack of qjswasm")
target_link_options(qjswasm PRIVATE
    "LINKER:--stack-first"
    "LINKER:-z,stack-size=${QJSWASM_STACK_SIZE}"
    # Go resets the stack pointer when it restores a snapshot into a runtime
    # that a trap left mid-call, and leaves the unused stack out of snapshots.
    "LINKER:--export=__stack_pointer"
    "LINKER:--export=__stack_low"
    "LINKER:--export=__stack_high"
)

target_compile_options(qjswasm PRIVATE "-fvisibility=default")

target_compile_definitions(qjswasm PRIVATE ${qjs_defines})

target_link_libraries(qjswasm qjs)

if(NOT WIN32)
    set_target_properties(qjswasm PROPERTIES ENABLE_EXPORTS TRUE)
endif()

if(QJS_BUILD_CLI_WITH_MIMALLOC OR QJS_BUILD_CLI_WITH_STATIC_MIMALLOC)
    find_package(mimalloc REQUIRED)
    if(QJS_BUILD_CLI_WITH_STATIC_MIMALLOC)
        target_link_libraries(qjswasm mimalloc-static)
    else()
        target_link_libraries(qjswasm mimalloc)
    endif()
endif()
