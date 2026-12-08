//go:build windows

// Package winsvc LinkHub 内置 Windows 服务（P0）：SYSTEM 自启动 + 会话跟随。
//
// 架构：服务本体（会话 0）只做编排——解析当前活动控制台会话，把
// linkhub.exe -service-agent 以 SYSTEM 令牌（改写 TokenSessionId）拉进该会话。
// 登录前的锁屏页（LogonUI 会话）同样可拉起，覆盖"重启后不登录直接连"场景；
// 注销/锁屏/会话切换由 SERVICE_CONTROL_SESSIONCHANGE + 10s 轮询兜底，
// 杀旧 agent 拉新 agent。采集/输入注入全在 agent 进程内，随所在会话桌面。
//
// 配置：服务环境没有用户变量，agent 启动时读 exe 同目录 linkhub.env（KEY=VALUE）。
// 日志：agent 无控制台，落盘 exe 同目录 linkhub-service.log。
package winsvc

import (
	"fmt"
	"log"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceName  = "LinkHub"
	serviceDesc  = "灵枢 LinkHub 节点服务：SYSTEM 自启动，登录前/锁屏可控。配置见 exe 同目录 linkhub.env，日志 linkhub-service.log"
	agentArg     = "-service-agent"
	noActiveSess = 0xFFFFFFFF
)

var (
	advapi32                    = windows.NewLazySystemDLL("advapi32.dll")
	kernel32                    = windows.NewLazySystemDLL("kernel32.dll")
	pCreateProcessAsUser        = advapi32.NewProc("CreateProcessAsUserW")
	pWTSGetActiveConsoleSession = kernel32.NewProc("WTSGetActiveConsoleSessionId")
)

// HandleCommand 处理 service 子命令（install/uninstall/start/stop/status/run）；
// 非 service 调用返回 false，main 继续正常启动
func HandleCommand() bool {
	if len(os.Args) < 2 || os.Args[1] != "service" {
		return false
	}
	sub := ""
	if len(os.Args) >= 3 {
		sub = os.Args[2]
	}
	var err error
	switch sub {
	case "install":
		err = install()
	case "uninstall":
		err = uninstall()
	case "start":
		err = start()
	case "stop":
		err = stopSvc()
	case "status":
		err = status()
	case "run": // SCM 入口（CreateService 的启动参数），勿手工调用
		err = svc.Run(serviceName, &handler{})
	default:
		fmt.Fprintln(os.Stderr, "用法: linkhub.exe service <install|uninstall|start|stop|status|run>")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "service %s 失败: %v\n", sub, err)
		os.Exit(1)
	}
	return true
}

func connect() (*mgr.Mgr, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, fmt.Errorf("连接服务管理器失败（需以管理员运行）: %w", err)
	}
	return m, nil
}

func install() error {
	m, err := connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// 幂等重装：已存在先停后删（二进制路径变化/升级自愈）
	if s, err := m.OpenService(serviceName); err == nil {
		s.Control(svc.Stop)
		s.Delete()
		s.Close()
		time.Sleep(500 * time.Millisecond)
	}
	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName: "LinkHub 节点服务",
		Description: serviceDesc,
		StartType:   mgr.StartAutomatic,
	}, "service", "run")
	if err != nil {
		return fmt.Errorf("创建服务失败: %w", err)
	}
	defer s.Close()
	fmt.Printf("服务 %s 已安装（开机自启）: %s service run\n", serviceName, exe)
	return nil
}

func uninstall() error {
	m, err := connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("服务不存在: %w", err)
	}
	defer s.Close()
	s.Control(svc.Stop)
	if err := s.Delete(); err != nil {
		return fmt.Errorf("删除服务失败: %w", err)
	}
	fmt.Printf("服务 %s 已卸载\n", serviceName)
	return nil
}

func start() error {
	m, err := connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("服务未安装（先 service install）: %w", err)
	}
	defer s.Close()
	if err := s.Start(); err != nil {
		return fmt.Errorf("启动失败: %w", err)
	}
	fmt.Printf("服务 %s 已启动\n", serviceName)
	return nil
}

func stopSvc() error {
	m, err := connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("服务未安装: %w", err)
	}
	defer s.Close()
	if _, err := s.Control(svc.Stop); err != nil {
		return fmt.Errorf("停止失败: %w", err)
	}
	fmt.Printf("服务 %s 已停止\n", serviceName)
	return nil
}

func status() error {
	m, err := connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		fmt.Printf("服务 %s：未安装\n", serviceName)
		return nil
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return err
	}
	names := map[svc.State]string{
		svc.Stopped: "已停止", svc.StartPending: "启动中", svc.StopPending: "停止中",
		svc.Running: "运行中", svc.ContinuePending: "恢复中", svc.PausePending: "暂停中", svc.Paused: "已暂停",
	}
	fmt.Printf("服务 %s：%s\n", serviceName, names[st.State])
	return nil
}

// ---------- SCM 服务本体：编排 agent ----------

type handler struct{}

func (h *handler) Execute(_ []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	s <- svc.Status{State: svc.StartPending}
	sup := &supervisor{}
	sup.sync()
	s <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange}
	log.Printf("[winsvc] 服务运行中，agent 编排开始")
	// 10s 轮询兜底：SESSIONCHANGE 事件在个别路径（注销→登录界面）不保证送达
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Stop, svc.Shutdown:
				s <- svc.Status{State: svc.StopPending}
				sup.stop()
				return false, 0
			case svc.SessionChange:
				sup.sync()
			}
		case <-tick.C:
			sup.sync()
		}
	}
}

// supervisor agent 进程守护：保证"活动控制台会话里恰好有一个 SYSTEM agent"
type supervisor struct {
	mu      sync.Mutex
	proc    windows.Handle
	pid     uint32
	session uint32
}

func (s *supervisor) sync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := activeSession()
	if s.proc != 0 {
		if !s.alive() {
			log.Printf("[winsvc] agent(pid=%d) 已退出，重新拉起", s.pid)
			s.kill()
		} else if sess != s.session {
			log.Printf("[winsvc] 活动会话 %d→%d，迁移 agent", s.session, sess)
			s.kill()
		} else {
			return // 健康且会话未变
		}
	}
	if sess == noActiveSess {
		return // 无活动控制台会话（极端瞬态），下轮再说
	}
	proc, pid, err := spawnAgentInSession(sess)
	if err != nil {
		log.Printf("[winsvc] 拉起 agent 失败(会话 %d): %v", sess, err)
		return
	}
	s.proc, s.pid, s.session = proc, pid, sess
	log.Printf("[winsvc] agent 已拉起 pid=%d 会话=%d", pid, sess)
}

func (s *supervisor) alive() bool {
	if s.proc == 0 {
		return false
	}
	ev, _ := windows.WaitForSingleObject(s.proc, 0)
	return ev == 0x102 // WAIT_TIMEOUT = 仍在运行
}

func (s *supervisor) kill() {
	if s.proc == 0 {
		return
	}
	windows.TerminateProcess(s.proc, 1)
	windows.WaitForSingleObject(s.proc, 5000) // 等端口释放（SO_EXCLUSIVEADDRUSE 下新 agent 才能绑定）
	windows.CloseHandle(s.proc)
	s.proc = 0
}

func (s *supervisor) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kill()
}

// activeSession 当前活动控制台会话 ID（登录前 LogonUI 所在会话也算）
func activeSession() uint32 {
	r, _, _ := pWTSGetActiveConsoleSession.Call()
	return uint32(r)
}

// spawnAgentInSession 以 SYSTEM 令牌（改 TokenSessionId）把 agent 拉进指定会话。
// 不依赖用户令牌——登录前没有用户令牌可用，SYSTEM 的 SeTcbPrivilege 允许改会话 ID
func spawnAgentInSession(sessionID uint32) (windows.Handle, uint32, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, 0, err
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &tok); err != nil {
		return 0, 0, fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer tok.Close()
	var dup windows.Token
	if err := windows.DuplicateTokenEx(tok, windows.MAXIMUM_ALLOWED, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &dup); err != nil {
		return 0, 0, fmt.Errorf("DuplicateTokenEx: %w", err)
	}
	defer dup.Close()
	if err := windows.SetTokenInformation(dup, windows.TokenSessionId,
		(*byte)(unsafe.Pointer(&sessionID)), uint32(unsafe.Sizeof(sessionID))); err != nil {
		return 0, 0, fmt.Errorf("SetTokenInformation(TokenSessionId=%d): %w", sessionID, err)
	}
	var si windows.StartupInfo
	si.Desktop = windows.StringToUTF16Ptr(`winsta0\default`)
	si.Flags = windows.STARTF_USESHOWWINDOW
	si.ShowWindow = windows.SW_HIDE
	var pi windows.ProcessInformation
	exeP, _ := windows.UTF16PtrFromString(exe)
	cmdP, _ := windows.UTF16PtrFromString(fmt.Sprintf(`"%s" %s`, exe, agentArg))
	r, _, callErr := pCreateProcessAsUser.Call(
		uintptr(dup),
		uintptr(unsafe.Pointer(exeP)),
		uintptr(unsafe.Pointer(cmdP)),
		0, 0, 0, // 进程/线程安全属性默认，不继承句柄
		uintptr(windows.CREATE_UNICODE_ENVIRONMENT|windows.CREATE_NO_WINDOW),
		0, 0, // 继承服务环境；cwd 默认
		uintptr(unsafe.Pointer(&si)),
		uintptr(unsafe.Pointer(&pi)))
	if r == 0 {
		return 0, 0, fmt.Errorf("CreateProcessAsUser: %w", callErr)
	}
	windows.CloseHandle(pi.Thread)
	return windows.Handle(pi.Process), pi.ProcessId, nil
}
