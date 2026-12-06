//go:build !darwin && !windows

package main

// Linux 等未支持平台不嵌入授权助手（运行时会回退到磁盘查找）；
// 这里提供符号占位，保证跨平台编译与 IDE 检查通过。
var embeddedHelper []byte
