vcpkg_check_linkage(ONLY_STATIC_LIBRARY)

vcpkg_from_github(
    OUT_SOURCE_PATH SOURCE_PATH
    REPO ARM-software/kleidiai
    REF "v${VERSION}"
    SHA512 a3e9b3b4137c4acfbefe018530310245652250200d48952b66b2d9d61e2fedd52740140f037f145ed13fc287bb72fad4ca6edd2c6346a6ffa32f49750b9bc1c5
    HEAD_REF main
)

vcpkg_cmake_configure(
    SOURCE_PATH "${SOURCE_PATH}"
    WINDOWS_USE_MSBUILD
    OPTIONS
        -DKLEIDIAI_BUILD_TESTS=OFF
        -DKLEIDIAI_BUILD_BENCHMARK=OFF
)

vcpkg_cmake_install()
vcpkg_cmake_config_fixup(
    CONFIG_PATH "lib/cmake/KleidiAI"
)
file(REMOVE_RECURSE "${CURRENT_PACKAGES_DIR}/debug/include")
file(REMOVE_RECURSE "${CURRENT_PACKAGES_DIR}/debug/share")
file(REMOVE_RECURSE
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_clamp_f32_f16p_qai4c32p"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_clamp_f32_u8p_u8p"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_clamp_qai8_qai8_qsi4cxp"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_clamp_qai8_qai8_qsu2cxp"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_clamp_qai8_qai8p_qsi4cxp"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_clamp_qai8_qai8p_qsu2cxp"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_i32_u8p_u8p"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/matmul/matmul_clamp_bf16_qai8dxp_qsi8cxp"
    "${CURRENT_PACKAGES_DIR}/include/kai/ukernels/softmax/softmax_f32_f32"
)

file(GLOB LICENSE_FILES
    "${SOURCE_PATH}/LICENSES/*"
)
vcpkg_install_copyright(
    FILE_LIST ${LICENSE_FILES}
)
