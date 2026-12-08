@echo off
chcp 65001 >nul
setlocal
:: ============================================================
:: LinkHub Windows 服务模式一键部署（P0）
:: SYSTEM 自启动 + 登录前/锁屏可控，替代旧 schtasks 方案
:: 用法：右键"以管理员身份运行"
:: ============================================================
net session >nul 2>&1
if errorlevel 1 (
    echo [错误] 请右键"以管理员身份运行"
    pause
    exit /b 1
)

:: 定位 exe（scripts\ 下双击 → 回退 ..\backend\linkhub.exe）
set "EXE=%~dp0linkhub.exe"
if not exist "%EXE%" set "EXE=%~dp0..\backend\linkhub.exe"
if not exist "%EXE%" (
    echo [错误] 未找到 linkhub.exe（先在 backend 目录执行 go build -o linkhub.exe .）
    pause
    exit /b 1
)
for %%i in ("%EXE%") do set "EXEDIR=%%~dpi"

:: 旧 schtasks 方案迁移：存在则删除，避免与服务双实例抢 8000 端口
schtasks /Query /TN "LinkHub" >nul 2>&1
if not errorlevel 1 (
    echo [迁移] 删除旧计划任务 LinkHub（schtasks 方案已被内置服务取代）
    schtasks /End /TN "LinkHub" >nul 2>&1
    schtasks /Delete /TN "LinkHub" /F >nul 2>&1
)

:: 配置文件模板（服务环境无用户变量，全部走 exe 同目录 linkhub.env）
if not exist "%EXEDIR%linkhub.env" (
    (
        echo # LinkHub 服务配置：每行 KEY=VALUE，# 为注释；改完执行 linkhub.exe service stop 再 start 生效
        echo LINKHUB_CLUSTER_ENABLED=true
        echo LINKHUB_CLUSTER_TOKEN=请改成与39一致的令牌
        echo LINKHUB_CLUSTER_SEEDS=http://10.110.20.149:8000
        echo LINKHUB_DESKTOP_SCALE=0.5
        echo LINKHUB_NODE_NAME=%COMPUTERNAME%
    ) > "%EXEDIR%linkhub.env"
    echo [提示] 已生成配置模板 %EXEDIR%linkhub.env
    echo        请编辑填入集群令牌后重新运行本脚本
    pause
    exit /b 0
)

"%EXE%" service stop >nul 2>&1
"%EXE%" service install
if errorlevel 1 (
    echo [错误] 服务安装失败
    pause
    exit /b 1
)
"%EXE%" service start
if errorlevel 1 (
    echo [错误] 服务启动失败
    pause
    exit /b 1
)
echo.
echo 服务已启动（SYSTEM，开机自启，锁屏/登录前可控）
echo 日志：%EXEDIR%linkhub-service.log
"%EXE%" service status
pause
