@echo off
chcp 65001 >nul
title ChinaCPA 国产反代网关
cd /d "%~dp0"
tasklist /FI "IMAGENAME eq chinacpa.exe" 2>NUL | find /I "chinacpa.exe" >NUL
if not errorlevel 1 (
  echo [ChinaCPA] 检测到 chinacpa.exe 已在运行，请先关闭旧窗口再启动。
  pause
  exit /b 1
)
where go >NUL 2>NUL
if errorlevel 1 (
  if exist "D:\tools\go\bin\go.exe" set "PATH=D:\tools\go\bin;%PATH%"
)
where go >NUL 2>NUL
if not errorlevel 1 (
  echo [ChinaCPA] 构建中...
  go build -o chinacpa.exe ./cmd/chinacpa
  if errorlevel 1 (
    echo [ChinaCPA] 构建失败！未启动新版，请检查上方编译错误。
    pause
    exit /b 1
  )
) else if not exist chinacpa.exe (
  echo [ChinaCPA] 未找到 Go 编译器且当前目录无 chinacpa.exe。
  pause
  exit /b 1
)
echo [ChinaCPA] 启动中...（监听端口见下方日志或 config.json）
chinacpa.exe -config config.json
pause
