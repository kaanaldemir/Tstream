cmake_minimum_required(VERSION 3.20)
project(audioshim LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

add_executable(audioshim
  src/main.cpp
)

target_compile_definitions(audioshim PRIVATE UNICODE _UNICODE)
target_compile_options(audioshim PRIVATE /W4 /permissive-)

# Windows libs
target_link_libraries(audioshim
  PRIVATE
    ole32.lib
    oleaut32.lib
    avrt.lib
    mmdevapi.lib
    audioclient.lib
)

# Make a small exe
if (MSVC)
  target_link_options(audioshim PRIVATE /SUBSYSTEM:CONSOLE /ENTRY:mainCRTStartup)
endif()
