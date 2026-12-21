package servers

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SkyPanel/SkyPanel/v3/conditions"
	"github.com/SkyPanel/SkyPanel/v3/files"
	"github.com/SkyPanel/SkyPanel/v3/internal/config"
	"github.com/SkyPanel/SkyPanel/v3/internal/database"
	"github.com/SkyPanel/SkyPanel/v3/internal/logging"
	"github.com/SkyPanel/SkyPanel/v3/internal/models"
	"github.com/SkyPanel/SkyPanel/v3/internal/offsite"
	"github.com/SkyPanel/SkyPanel/v3/internal/services"
	"github.com/SkyPanel/SkyPanel/v3/internal/utils"
	"github.com/SkyPanel/SkyPanel/v3/pkg/skypanel"
	"github.com/gofrs/uuid/v5"
	"github.com/shirou/gopsutil/cpu"
	"github.com/shirou/gopsutil/mem"
	"github.com/spf13/cast"
)

// messages for a failed uninstall
const (
	uninstallErrorFmt  = "Error uninstalling server: %s"
	uninstallFailedMsg = "Failed to uninstall server\n"
)

type Server struct {
	skypanel.DaemonServer
	skypanel.Server

	CrashCounter       int                   `json:"-"`
	RunningEnvironment *skypanel.Environment `json:"-"`
	Scheduler          *Scheduler            `json:"-"`
	stopChan           chan bool
	waitForConsole     sync.Locker
	fileServer         files.FileServer
	// backupState is backupIdle, backupRunning or restoreRunning. One atomic value, so two
	// requests cannot both pass the "nothing in progress" check and run at the same time
	backupState atomic.Int32
	// stopRequested is set when someone stops or kills the server, so its exit is not
	// mistaken for a crash (or answered with an automatic restart)
	stopRequested atomic.Bool
	// exitHandled is set once the last exit went through afterExit (a stop someone asked for,
	// a clean exit, or a crash that was reported), so the admin channel's offline alert only
	// covers servers that vanished without any of those
	exitHandled atomic.Bool
	// startedAt is when the current run began, used to forgive old crashes
	startedAt atomic.Int64
	// installRunning is claimed for the whole install: checking IsIdle and then setting the
	// environment's flag let two requests both pass and install over each other
	installRunning atomic.Bool
	// keepAliveStop ends the current run's keep-alive sender; nil when none is running
	keepAliveStop chan struct{}
	keepAliveMu   sync.Mutex
	// disk is the folder size the disk limit is checked against
	disk diskUsage
	// attachMu stops the boot-time re-attach and a command arriving at the same moment from
	// both attaching to the same running container
	attachMu sync.Mutex
}

var queue *list.List
var lock = sync.Mutex{}
var startQueueTicker, statTicker, systemStatusTicker *time.Ticker
var running = false

// Tracking de estado anterior para alertas
var serverStateTracking = make(map[string]*serverState)
var stateTrackingLock = sync.RWMutex{}

type serverState struct {
	wasRunning bool
	lastStats  *skypanel.ServerStats
	lastAlert  map[string]time.Time // Para evitar spam de alertas
	// offlineSince is when the server was seen stopped without a known reason; the admin
	// alert waits a little in case the stop or crash is still being processed
	offlineSince time.Time
}

// forgetServerState drops what is kept in memory for a deleted server: its alert state and
// its last game query. Nothing removes them otherwise, and a server created again with the
// id would inherit them.
func forgetServerState(serverID string) {
	stateTrackingLock.Lock()
	delete(serverStateTracking, serverID)
	stateTrackingLock.Unlock()

	queryLock.Lock()
	delete(queryCache, serverID)
	delete(sourceQueryMisses, serverID)
	queryLock.Unlock()
}

// offlineAlertDelay gives afterExit time to explain an exit before the admin is told
const offlineAlertDelay = 15 * time.Second

var ErrServerTypeRequired = errors.New("server type is required")
var ErrEnvironmentTypeRequired = errors.New("environment type is required")

func InitService() {
	queue = list.New()
	running = true
	go processQueue()
	go processStats()
	go processPlayers()
	go processSystemStatus()
	// remote nodes run without the panel, so the panel asks them for their servers' states
	go processRemoteStatus()
	// servers that kept running while the daemon was down get their console back
	go reattachRunningServers()
	// Trackear uptime inicialmente para todos los servidores
	go trackUptimeForAllServers()
}

func StartViaService(p *Server) {
	lock.Lock()
	defer func() {
		lock.Unlock()
	}()

	if running {
		queue.PushBack(p)
	}
}

func ShutdownService() {
	if !running {
		return
	}

	lock.Lock()
	defer func() {
		lock.Unlock()
	}()

	running = false
	SaveAllMetrics()
	// the tickers are created by their goroutines, so a very early shutdown can find them unset
	if startQueueTicker != nil {
		startQueueTicker.Stop()
	}
	if statTicker != nil {
		statTicker.Stop()
	}
	if systemStatusTicker != nil {
		systemStatusTicker.Stop()
	}
}

func processQueue() {
	startQueueTicker = time.NewTicker(time.Second)
	for range startQueueTicker.C {
		lock.Lock()
		next := queue.Front()
		if next != nil {
			queue.Remove(next)
		}
		lock.Unlock()
		if next == nil {
			continue
		}
		program := next.Value.(*Server)
		if run, _ := program.IsRunning(); !run {
			err := program.Start()
			if err != nil {
				logging.Error.Printf("[%s] Error starting server: %s", program.ID(), err)
			}
		}
	}
}

// playerSampleEvery is how often the player count of running servers goes into their history
const playerSampleEvery = time.Minute

func processPlayers() {
	ticker := time.NewTicker(playerSampleEvery)
	for now := range ticker.C {
		if !running {
			ticker.Stop()
			return
		}
		samplePlayers(now)
	}
}

func processStats() {
	statTicker = time.NewTicker(5 * time.Second)
	for range statTicker.C {
		SendStatsForServers()
		// También trackear uptime aunque no haya stats disponibles
		go trackUptimeForAllServers()
	}
}

// uptimeTracking is set while a round of uptime tracking runs, so a slow database does not
// make the next tick overlap it and record a server twice
var uptimeTracking atomic.Bool

// trackUptimeForAllServers is the only place uptime is recorded. It only runs where the
// panel runs: a daemon-only node has no panel database to write to.
func trackUptimeForAllServers() {
	if !config.PanelEnabled.Value() || !uptimeTracking.CompareAndSwap(false, true) {
		return
	}
	defer uptimeTracking.Store(false)

	for _, server := range GetAll() {
		trackUptime(server)
	}
}

func processSystemStatus() {
	systemStatusTicker = time.NewTicker(1 * time.Minute)
	for range systemStatusTicker.C {
		go sendSystemStatusToDiscord()
	}
}

func sendSystemStatusToDiscord() {
	// the report reads the panel database, which a daemon-only node does not have
	if !running || !config.PanelEnabled.Value() {
		return
	}

	ds := services.GetDiscordService()
	if ds == nil {
		return
	}
	if config.DiscordWebhookSystem.Value() == "" && config.DiscordWebhookNode.Value() == "" {
		return
	}

	// a panel without servers of its own still reports its remote nodes
	allServers := GetAll()

	// Obtener información de los nodos y servidores desde la base de datos
	db, err := database.GetConnection()
	if err != nil {
		logging.Error.Printf("Error getting database connection for node status: %s", err)
		return
	}

	ss := &services.Server{DB: db}
	ns := &services.Node{DB: db}
	nodes, err := ns.GetAll()
	if err != nil {
		logging.Error.Printf("Error getting nodes from database: %s", err)
		return
	}

	// Crear un mapa de servidor ID a node ID desde la base de datos
	serverNodeMap := serverNodeIDs(ss, allServers)

	serverInfos := make([]services.ServerInfo, 0, len(allServers))
	nodeServerMap := make(map[uint][]services.ServerInfo)

	for _, server := range allServers {
		serverInfo := systemStatusInfo(server)
		serverInfos = append(serverInfos, serverInfo)

		// Agrupar por nodo
		nodeID := serverNodeMap[server.ID()]
		nodeServerMap[nodeID] = append(nodeServerMap[nodeID], serverInfo)
	}

	// Enviar el reporte del sistema a Discord
	err = ds.SendSystemStatus(serverInfos)
	if err != nil {
		logging.Error.Printf("Error sending system status to Discord: %s", err)
	}

	// Enviar estado de cada nodo a Discord
	for _, node := range nodes {
		sendNodeStatusToDiscord(ds, ns, node, nodeServerMap[node.ID])
	}
}

// serverNodeIDs maps each server to its node from the database; servers missing there,
// or without a node, count as the local node (0)
func serverNodeIDs(ss *services.Server, allServers []*Server) map[string]uint {
	serverNodeMap := make(map[string]uint)
	for _, server := range allServers {
		serverModel, err := ss.Get(server.ID())
		if err != nil {
			// Si no se encuentra en la BD, asumimos nodo local (0)
			serverNodeMap[server.ID()] = 0
			continue
		}
		nodeID := serverModel.NodeID
		if nodeID == 0 || serverModel.RawNodeID == nil {
			nodeID = 0 // Nodo local
		}
		serverNodeMap[server.ID()] = nodeID
	}
	return serverNodeMap
}

// systemStatusInfo is one server's line in the system status report
func systemStatusInfo(server *Server) services.ServerInfo {
	isRunning, err := server.IsRunning()
	if err != nil {
		logging.Error.Printf("[%s] Error checking server status for system status: %s", server.ID(), err)
		isRunning = false
	}

	serverName := server.Server.Display
	if serverName == "" {
		serverName = server.ID()
	}

	serverInfo := services.ServerInfo{
		Name:      serverName,
		ID:        server.ID(),
		IsRunning: isRunning,
		CPU:       0.0,
		Memory:    0.0,
	}

	// Obtener estadísticas si el servidor está corriendo
	if isRunning {
		stats, err := server.GetEnvironment().GetStats()
		if err == nil && stats != nil {
			serverInfo.CPU = stats.CPU
			serverInfo.Memory = stats.Memory
		}
	}
	return serverInfo
}

// sendNodeStatusToDiscord reports one node. serversForNode are the servers this process runs
// there, which is only the panel's own node: a remote node's come from the status poller.
func sendNodeStatusToDiscord(ds *services.DiscordService, ns *services.Node, node *models.Node, serversForNode []services.ServerInfo) {
	// without a node webhook there is nothing to send, so remote nodes are not asked either
	if config.DiscordWebhookNode.Value() == "" {
		return
	}

	nodeName := node.Name
	if nodeName == "" || node.IsLocal() {
		nodeName = services.NotificationText("nodeStatus.localNode")
	}

	var err error
	if node.IsLocal() {
		// the panel's own machine is only right for the panel's node
		online, offline := countRunning(serversForNode)
		err = sendNodeReport(ds, node, nodeName, len(serversForNode), online, offline, localNodeHardware())
	} else {
		err = sendRemoteNodeReport(ds, ns, node, nodeName)
	}
	if err != nil {
		logging.Error.Printf("Error sending node status to Discord for node %s: %s", nodeName, err)
	}
}

// sendRemoteNodeReport reports a remote node from the status poller's last answer. A node that
// did not answer is reported as such: its servers' states and its machine are unknown, only how
// many servers the panel places there is shown.
func sendRemoteNodeReport(ds *services.DiscordService, ns *services.Node, node *models.Node, nodeName string) error {
	status := remoteNodeStatus(ns, node)
	if !status.reachable {
		return ds.SendNodeUnreachable(status.total, nodeName, node.PublicHost, node.PublicPort)
	}
	online, offline := status.onlineOffline()
	return sendNodeReport(ds, node, nodeName, len(status.running), online, offline, remoteNodeHardware(ns, node))
}

// sendNodeReport sends the report of a node that answered
func sendNodeReport(ds *services.DiscordService, node *models.Node, nodeName string, total, online, offline int, hw nodeHardware) error {
	return ds.SendNodeStatus(services.NodeStatus{
		NodeName:       nodeName,
		PublicHost:     node.PublicHost,
		PublicPort:     node.PublicPort,
		TotalServers:   total,
		OnlineServers:  online,
		OfflineServers: offline,
		CPUModel:       hw.cpuModel,
		CPUCores:       hw.cpuCores,
		CPUThreads:     hw.cpuThreads,
		CPUGhz:         hw.cpuGhz,
		MemTotal:       hw.memTotal,
		MemUsed:        hw.memUsed,
		OSName:         hw.osName,
	})
}

// countRunning counts the servers by state
func countRunning(infos []services.ServerInfo) (online, offline int) {
	for _, info := range infos {
		if info.IsRunning {
			online++
		} else {
			offline++
		}
	}
	return
}

// nodeHardware is the machine part of a node's Discord report. Fields left empty or zero
// are left out of the message.
type nodeHardware struct {
	cpuModel   string
	cpuCores   int
	cpuThreads int
	cpuGhz     float64
	memTotal   uint64
	memUsed    uint64
	osName     string
}

// unknownCPUModel is what SendNodeStatus takes as "no CPU model to show"
const unknownCPUModel = "Desconocido"

// localNodeHardware describes the machine this process runs on
func localNodeHardware() nodeHardware {
	hw := nodeHardware{}
	hw.cpuModel, hw.cpuCores, hw.cpuThreads, hw.cpuGhz = hostCPUSummary()
	if memInfo, err := mem.VirtualMemory(); err == nil {
		hw.memTotal = memInfo.Total
		hw.memUsed = memInfo.Used
	}
	// Sistema operativo - obtener información detallada como neofetch/fastfetch
	hw.osName = getOSName()
	return hw
}

// nodeSystemTimeout bounds the call to a remote node, so one that does not answer cannot
// hold up the reports of the others
const nodeSystemTimeout = 10 * time.Second

// nodeSystemInfo is the part of a daemon's /daemon/system answer the node report uses
type nodeSystemInfo struct {
	OS          string `json:"os"`
	Platform    string `json:"platform"`
	PlatformVer string `json:"platformVersion"`
	CPUModel    string `json:"cpuModel"`
	CPUCores    int    `json:"cpuCores"`
	CPUThreads  int    `json:"cpuThreads"`
	MemoryTotal uint64 `json:"memoryTotal"`
	MemoryUsed  uint64 `json:"memoryUsed"`
}

// remoteNodeHardware asks the node's daemon for its machine, as the node page does. When the
// node does not answer the hardware is left out of the report rather than filled with the
// panel's own machine.
func remoteNodeHardware(ns *services.Node, node *models.Node) nodeHardware {
	ctx, cancel := context.WithTimeout(context.Background(), nodeSystemTimeout)
	defer cancel()

	res, err := ns.CallNodeContext(ctx, node, "GET", "/daemon/system", nil, nil)
	if err != nil {
		logging.Error.Printf("Error getting system info of node %s for Discord: %s", node.Name, err)
		return nodeHardware{cpuModel: unknownCPUModel}
	}
	defer utils.CloseResponse(res)

	var info nodeSystemInfo
	if res.StatusCode != http.StatusOK {
		logging.Error.Printf("Error getting system info of node %s for Discord: status %d", node.Name, res.StatusCode)
		return nodeHardware{cpuModel: unknownCPUModel}
	}
	if err := json.NewDecoder(res.Body).Decode(&info); err != nil {
		logging.Error.Printf("Error reading system info of node %s for Discord: %s", node.Name, err)
		return nodeHardware{cpuModel: unknownCPUModel}
	}
	return info.hardware()
}

// hardware turns the daemon's answer into the report's fields. The daemon does not send the
// CPU frequency, so that field is left out for remote nodes.
func (info nodeSystemInfo) hardware() nodeHardware {
	hw := nodeHardware{
		cpuModel:   info.CPUModel,
		cpuCores:   info.CPUCores,
		cpuThreads: info.CPUThreads,
		memTotal:   info.MemoryTotal,
		memUsed:    info.MemoryUsed,
		osName:     strings.TrimSpace(info.Platform + " " + info.PlatformVer),
	}
	if hw.cpuModel == "" {
		hw.cpuModel = unknownCPUModel
	}
	if hw.osName == "" {
		hw.osName = info.OS
	}
	return hw
}

// hostCPUSummary returns the CPU model, physical cores, threads and GHz of this machine
func hostCPUSummary() (string, int, int, float64) {
	cpuInfo, err := cpu.Info()
	haveInfo := err == nil && len(cpuInfo) > 0
	cpuThreads := int(runtime.NumCPU()) // Núcleos lógicos (hilos) - esto siempre es correcto

	cpuCores := 0
	// Obtener cores físicos leyendo /proc/cpuinfo en Linux
	if runtime.GOOS == "linux" {
		cpuCores = linuxPhysicalCores()
	}

	// Si no se pudo obtener cores físicos, usar cpu.Info como fallback
	if cpuCores == 0 {
		cpuCores = cpuInfoCores(cpuInfo, haveInfo, cpuThreads)
	}

	// Obtener modelo y frecuencia del CPU
	cpuModel := unknownCPUModel
	cpuGhz := 0.0
	if haveInfo {
		cpuModel = cpuInfo[0].ModelName
		for _, info := range cpuInfo {
			if info.Mhz > 0 {
				cpuGhz = info.Mhz / 1000.0 // Convertir MHz a GHz
				break
			}
		}
	}
	return cpuModel, cpuCores, cpuThreads, cpuGhz
}

// cpuInfoCores adds up the cores cpu.Info reports, or guesses threads / 2 without it
func cpuInfoCores(cpuInfo []cpu.InfoStat, haveInfo bool, cpuThreads int) int {
	if !haveInfo {
		// Fallback final: usar hilos / 2 (asume hyperthreading)
		cpuCores := cpuThreads / 2
		if cpuCores == 0 {
			cpuCores = 1
		}
		return cpuCores
	}

	// Para sistemas con múltiples CPUs físicos, sumar los cores
	totalCores := int(0)
	for _, info := range cpuInfo {
		totalCores += int(info.Cores)
	}
	if totalCores > 0 {
		return totalCores
	}
	return 0
}

// linuxPhysicalCores counts the physical cores in /proc/cpuinfo, 0 when it cannot tell
func linuxPhysicalCores() int {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return 0
	}

	// /proc/cpuinfo está organizado en bloques separados por líneas vacías
	// Cada bloque representa un procesador lógico (thread)
	physicalCores := make(map[string]bool)
	coresPerSocket := make(map[string]int)

	// Dividir en bloques (cada bloque es un procesador lógico)
	blocks := strings.Split(string(data), "\n\n")
	for _, block := range blocks {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}

		physicalID, coreID := parseCPUInfoBlock(block, coresPerSocket)

		// Si tenemos physical id y core id, crear clave única para core físico
		if physicalID != "" && coreID != "" {
			physicalCores[physicalID+"-"+coreID] = true
		}
	}

	// Si encontramos cores físicos únicos, usarlos
	if len(physicalCores) > 0 {
		return len(physicalCores)
	}

	// Calcular: sumar cores de todos los sockets
	totalCores := 0
	for _, cores := range coresPerSocket {
		totalCores += cores
	}
	if totalCores > 0 {
		return totalCores
	}
	return 0
}

// parseCPUInfoBlock reads one processor block of /proc/cpuinfo, recording its socket's
// "cpu cores" in coresPerSocket
func parseCPUInfoBlock(block string, coresPerSocket map[string]int) (physicalID, coreID string) {
	// Procesar cada línea del bloque
	for _, line := range strings.Split(block, "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)

		switch key {
		case "physical id":
			physicalID = value
		case "core id":
			coreID = value
		case "cpu cores":
			if physicalID == "" {
				continue
			}
			if val, err := cast.ToIntE(value); err == nil {
				coresPerSocket[physicalID] = val
			}
		}
	}
	return physicalID, coreID
}

// getOSName obtiene el nombre detallado del sistema operativo como neofetch/fastfetch
func getOSName() string {
	goos := runtime.GOOS

	switch goos {
	case "linux":
		return linuxOSName()
	case "windows":
		return "Windows"
	case "darwin":
		return macOSName()
	case "freebsd":
		return "FreeBSD"
	case "openbsd":
		return "OpenBSD"
	case "netbsd":
		return "NetBSD"
	default:
		return goos
	}
}

func linuxOSName() string {
	// Intentar leer /etc/os-release primero (estándar systemd)
	if name := osReleaseName(); name != "" {
		return name
	}

	// Intentar /etc/lsb-release (Ubuntu/Debian)
	if name := lsbReleaseName(); name != "" {
		return name
	}

	// Intentar /etc/redhat-release (RedHat/CentOS/Fedora)
	if data, err := os.ReadFile("/etc/redhat-release"); err == nil {
		return strings.TrimSpace(string(data))
	}

	// Intentar /etc/debian_version (Debian)
	if data, err := os.ReadFile("/etc/debian_version"); err == nil {
		return "Debian " + strings.TrimSpace(string(data))
	}

	// Intentar /etc/arch-release (Arch Linux)
	if _, err := os.Stat("/etc/arch-release"); err == nil {
		return "Arch Linux"
	}

	// Fallback
	return "Linux"
}

// osReleaseName reads /etc/os-release, empty when it is missing or names nothing
func osReleaseName() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	var prettyName, name, version string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "PRETTY_NAME="):
			val := strings.TrimPrefix(line, "PRETTY_NAME=")
			// Remover comillas simples o dobles
			prettyName = strings.Trim(val, "\"'")
		case strings.HasPrefix(line, "NAME=") && name == "":
			val := strings.TrimPrefix(line, "NAME=")
			// Remover comillas simples o dobles
			name = strings.Trim(val, "\"'")
		case strings.HasPrefix(line, "VERSION=") && version == "":
			val := strings.TrimPrefix(line, "VERSION=")
			// Remover comillas simples o dobles
			version = strings.Trim(val, "\"'")
		}
	}
	if prettyName != "" {
		return prettyName
	}
	if name != "" && version != "" {
		return name + " " + version
	}
	return name
}

// lsbReleaseName reads /etc/lsb-release, empty when it is missing or names nothing
func lsbReleaseName() string {
	data, err := os.ReadFile("/etc/lsb-release")
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	var dist, release string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "DISTRIB_ID=") {
			dist = strings.TrimPrefix(line, "DISTRIB_ID=")
		} else if strings.HasPrefix(line, "DISTRIB_RELEASE=") {
			release = strings.TrimPrefix(line, "DISTRIB_RELEASE=")
		}
	}
	if dist != "" && release != "" {
		return dist + " " + release
	}
	return dist
}

func macOSName() string {
	// Intentar obtener la versión de macOS
	data, err := os.ReadFile("/System/Library/CoreServices/SystemVersion.plist")
	if err != nil {
		return "macOS"
	}
	content := string(data)
	// Buscar ProductVersion
	if idx := strings.Index(content, "<key>ProductVersion</key>"); idx != -1 {
		if idx2 := strings.Index(content[idx:], "<string>"); idx2 != -1 {
			start := idx + idx2 + 8
			if idx3 := strings.Index(content[start:], "</string>"); idx3 != -1 {
				version := strings.TrimSpace(content[start : start+idx3])
				return "macOS " + version
			}
		}
	}
	return "macOS"
}

func SendStatsForServers() {
	var wg sync.WaitGroup
	for _, v := range GetAll() {
		wg.Add(1)
		go func(p *Server) {
			defer wg.Done()
			stats, err := p.GetEnvironment().GetStats()
			if err != nil {
				return
			}

			_ = p.GetEnvironment().GetStatsTracker().WriteMessage(skypanel.Transmission{
				Message: stats,
				Type:    skypanel.MessageTypeStats,
			})

			p.recordMetrics(stats, time.Now())

			// Monitorear para alertas
			go func() {
				// a panic here would take every server on the node down with it
				defer skypanel.Recover()
				checkServerAlerts(p, stats)
			}()

			// Monitorear límite de disco
			go func() {
				defer skypanel.Recover()
				checkDiskLimit(p, stats)
			}()
		}(v)
	}
	wg.Wait()
}

func trackUptime(server *Server) {
	isRunning, err := server.IsRunning()
	if err != nil {
		return
	}

	db, err := database.GetConnection()
	if err != nil {
		return
	}

	us := &services.Uptime{DB: db}
	err = us.TrackStatus(server.ID(), isRunning)
	if err != nil {
		logging.Error.Printf("[%s] Error tracking uptime: %s", server.ID(), err)
	}
}

func checkDiskLimit(server *Server, stats *skypanel.ServerStats) {
	if stats == nil || stats.MaxStorage <= 0 {
		return
	}

	// Si el disco excede el límite (con un margen de 1MB para evitar falsos positivos)
	if stats.Disk > stats.MaxStorage+(1024*1024) {
		isRunning, _ := server.IsRunning()
		if isRunning {
			logging.Info.Printf("[%s] Server exceeded disk limit (%.2f MB > %.2f MB). Stopping server...", server.ID(), stats.Disk/1024/1024, stats.MaxStorage/1024/1024)
			server.RunningEnvironment.DisplayToConsole(true, fmt.Sprintf("\n[CRITICAL] The server has gone over its disk limit (%.2f MB / %.2f MB).\n[CRITICAL] Stopping the server to protect the node...\n", stats.Disk/1024/1024, stats.MaxStorage/1024/1024))

			// Detener el servidor
			err := server.Stop()
			if err != nil {
				logging.Error.Printf("[%s] Failed to stop server after exceeding disk limit: %s", server.ID(), err)
				_ = server.Kill() // Forzar kill si falla el stop
			}
		}
	}
}

func checkServerAlerts(server *Server, stats *skypanel.ServerStats) {
	stateTrackingLock.Lock()
	defer stateTrackingLock.Unlock()

	serverID := server.ID()
	isRunning, _ := server.IsRunning()

	// Obtener o crear estado anterior
	state, exists := serverStateTracking[serverID]
	if !exists {
		state = &serverState{
			wasRunning: isRunning,
			lastStats:  stats,
			lastAlert:  make(map[string]time.Time),
		}
		serverStateTracking[serverID] = state
		return // Primera vez, no enviar alertas
	}

	serverName := server.Server.Display
	if serverName == "" {
		serverName = serverID
	}

	// Verificar cambio de estado online/offline
	trackPowerChange(server, state, isRunning, serverName)

	// Verificar uso alto de recursos (solo si está online)
	if isRunning && stats != nil {
		checkResourceAlerts(server, state, stats, serverName)
	}

	// Actualizar stats anteriores
	state.lastStats = stats
}

// trackPowerChange alerts when the server comes online and, once offlineAlertDelay passes,
// when it went offline without a stop, clean exit or reported crash. Callers hold stateTrackingLock.
func trackPowerChange(server *Server, state *serverState, isRunning bool, serverName string) {
	serverID := server.ID()
	if state.wasRunning != isRunning {
		server.notifyPower(isRunning)
		ds := services.GetDiscordService()
		if isRunning {
			_ = ds.SendServerOnlineAlert(serverName, serverID)
		} else {
			// stops someone asked for are not news for the admin channel and crashes are
			// reported as they happen, so only an unexplained exit is worth an alert
			state.offlineSince = time.Now()
		}
		state.wasRunning = isRunning
	}
	if isRunning || server.exitHandled.Load() || server.stopRequested.Load() {
		state.offlineSince = time.Time{}
	} else if !state.offlineSince.IsZero() && time.Since(state.offlineSince) > offlineAlertDelay {
		_ = services.GetDiscordService().SendServerOfflineAlert(serverName, serverID)
		state.offlineSince = time.Time{}
	}
}

// checkResourceAlerts alerts on high CPU or memory at most every 5 minutes per resource.
// Callers hold stateTrackingLock.
func checkResourceAlerts(server *Server, state *serverState, stats *skypanel.ServerStats, serverName string) {
	now := time.Now()

	// CPU > 80% of what the server may use (a two-core server at one core is not high)
	cpu := stats.CPUPercent()
	if cpu > 80.0 {
		sendResourceAlert(server, state, now, serverName, resourceAlert{key: "cpu_high", resource: "CPU", value: cpu, limit: 80.0})
	}

	// RAM > 90%
	memory := memoryPercent(stats)
	if memory > 90.0 {
		sendResourceAlert(server, state, now, serverName, resourceAlert{key: "memory_high", resource: "Memoria", value: memory, limit: 90.0})
	}

	// Limpiar alertas antiguas si el recurso ya no está alto
	if cpu <= 80.0 {
		delete(state.lastAlert, "cpu_high")
	}
	if memory <= 90.0 {
		delete(state.lastAlert, "memory_high")
	}
}

// resourceAlert is one resource over its limit: which alert it is, what is high and by how much
type resourceAlert struct {
	key, resource string
	value, limit  float64
}

func sendResourceAlert(server *Server, state *serverState, now time.Time, serverName string, alert resourceAlert) {
	lastAlert, hasAlerted := state.lastAlert[alert.key]
	if hasAlerted && now.Sub(lastAlert) <= 5*time.Minute {
		return
	}
	ds := services.GetDiscordService()
	_ = ds.SendResourceAlert(serverName, server.ID(), resourceLabel(alert.resource, false), alert.value, alert.limit)
	server.notifyResource(alert.resource, alert.value, alert.limit)
	state.lastAlert[alert.key] = now
}

// crashCounterResetAfter is how long a server must run before a crash counts as the
// first of a new series
const crashCounterResetAfter = 10 * time.Minute

func (p *Server) ranLongerThan(d time.Duration) bool {
	started := p.startedAt.Load()
	return started > 0 && time.Since(time.Unix(0, started)) > d
}

// memoryPercent is memory use as a percentage. Docker reports bytes with a limit; other
// environments may already report a percentage (0-100) and no limit.
func memoryPercent(stats *skypanel.ServerStats) float64 {
	if stats.MaxMemory > 0 {
		return stats.Memory / stats.MaxMemory * 100
	}
	if stats.Memory <= 100 {
		return stats.Memory
	}
	return 0
}

type FileData struct {
	Contents      io.ReadCloser
	ContentLength int64
	FileList      []skypanel.FileDesc
	Name          string
}

func (p *Server) DataToMap() map[string]interface{} {
	var result = p.Server.DataToMap()
	result["rootDir"] = p.RunningEnvironment.GetRootDirectory()
	result["core:os"] = runtime.GOOS
	result["core:arch"] = runtime.GOARCH

	return result
}

func CreateProgram() *Server {
	p := &Server{
		Server: skypanel.Server{
			Execution: skypanel.Execution{
				AutoStart:               false,
				AutoRestartFromCrash:    false,
				AutoRestartFromGraceful: false,
				PreExecution:            make([]skypanel.ConditionalMetadataType, 0),
				PostExecution:           make([]skypanel.ConditionalMetadataType, 0),
				EnvironmentVariables:    make(map[string]string),
			},
			Type:           skypanel.Type{Type: "standard"},
			Variables:      make(map[string]skypanel.Variable),
			Display:        "Unknown server",
			Installation:   make([]skypanel.ConditionalMetadataType, 0),
			Uninstallation: make([]skypanel.ConditionalMetadataType, 0),
			Groups:         make([]skypanel.Group, 0),
		},
	}
	p.stopChan = make(chan bool, 1)
	p.waitForConsole = &sync.Mutex{}
	return p
}

// Start Starts the program.
// This includes starting the environment if it is not running.
// hostEnvironments run the server's processes on the node itself, as the panel's user
var hostEnvironments = map[string]bool{"host": true, "tty": true, "standard": true, "bubblewrap": true}

// checkEnvironmentAllowed refuses to run a server on the host while docker.disallowHost is on.
// It was only checked when a server was created or redefined: a definition that got onto the
// node another way (a restored backup, an older panel) still ran outside any container.
func (p *Server) checkEnvironmentAllowed() error {
	if p.Environment.Type == "docker" && !config.DockerEnabled.Value() {
		return ErrDockerDisabled
	}
	if config.DockerDisallowHost.Value() && hostEnvironments[p.Environment.Type] {
		p.RunningEnvironment.DisplayToConsole(true, "This node only runs servers in Docker containers (docker.disallowHost).\n")
		return fmt.Errorf("environment %q is disabled on this node (docker.disallowHost)", p.Environment.Type)
	}
	return nil
}

func (p *Server) Start() error {
	if err := p.IsIdle(); err != nil {
		return err
	}
	if err := p.checkEnvironmentAllowed(); err != nil {
		return err
	}
	// like Pterodactyl, a server that already filled its disk does not boot until files are deleted
	if err := p.CheckDiskSpace(true); err != nil {
		p.RunningEnvironment.DisplayToConsole(true, "The server has used all of its disk space. Delete files to free some before starting it.\n")
		return err
	}

	p.stopRequested.Store(false)
	p.startedAt.Store(time.Now().UnixNano())
	p.exitHandled.Store(false)
	p.Log(logging.Info, "Starting server %s", p.ID())
	p.RunningEnvironment.DisplayToConsole(true, "Starting server\n")

	process, err := GenerateProcess(p.Execution.PreExecution, p.RunningEnvironment, p.DataToMap(), p.Execution.EnvironmentVariables)
	if err != nil {
		p.Log(logging.Error, "Error generating pre-execution steps: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Error running pre execute\n")
		return err
	}

	err = process.Run(p)
	if err != nil {
		p.Log(logging.Error, "Error running pre-execution steps: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Error running pre execute\n")
		return err
	}

	command, err := p.resolveCommand()
	if err != nil {
		return err
	}

	if command.StdIn.Type == "" {
		command.StdIn = p.Execution.Stdin
	}

	data := p.DataToMap()

	// started before the process, so afterExit always finds it to stop, even when the game
	// exits at once; commands sent before the process is up are simply refused
	if p.KeepAlive.Frequency != "" && p.KeepAlive.Command != "" {
		p.startKeepAlive()
	}

	rawCommand := command.Command
	if p.isMinecraft() && !strings.Contains(rawCommand, "${jvmArgs}") {
		if strings.Contains(rawCommand, "-jar ") {
			rawCommand = strings.Replace(rawCommand, "-jar ", "${jvmArgs} -jar ", 1)
		} else if strings.Contains(rawCommand, "@libraries/") {
			rawCommand = strings.Replace(rawCommand, "@libraries/", "${jvmArgs} @libraries/", 1)
		}
	}

	commandLine := utils.ReplaceTokens(rawCommand, data)
	err = p.RunningEnvironment.ExecuteAsync(skypanel.ExecutionData{
		Command:     commandLine,
		Environment: utils.ReplaceTokensInMap(p.Execution.EnvironmentVariables, data),
		Variables:   p.DataToMap(),
		Callback:    p.afterExit,
		StdInConfig: command.StdIn,
	})

	if err != nil {
		p.stopKeepAlive()
		p.Log(logging.Error, "error starting server %s: %s", p.ID(), err)
		// the owner sees why, as in Pterodactyl: "Failed to start server" alone sends them to
		// the panel's logs, which only an administrator can read
		p.RunningEnvironment.DisplayToConsole(true, " Failed to start server: %s\n", startFailureReason(err))
		return err
	}

	// a world map writes its config on first start; fix the port and download consent then,
	// whether or not someone has the map tab open
	if p.installedWorldMap() != nil {
		p.ensureMapConfigured()
	}

	return err
}

// resolveCommand picks the command to run: a plain string, or the first entry of the list
// whose condition holds, falling back to the entry without a condition
func (p *Server) resolveCommand() (skypanel.Command, error) {
	if c, ok := p.Execution.Command.(string); ok {
		return skypanel.Command{Command: c}, nil
	}

	// we have a list
	var possibleCommands []skypanel.Command
	err := utils.UnmarshalTo(p.Execution.Command, &possibleCommands)
	if err != nil {
		return skypanel.Command{}, err
	}

	var defaultCommand skypanel.Command
	for _, v := range possibleCommands {
		if v.If == "" {
			defaultCommand = v
			break
		}
	}

	command, err := p.firstMatchingCommand(possibleCommands)
	if err != nil {
		return skypanel.Command{}, err
	}

	// if no command, use default
	if command.Command == "" {
		command = defaultCommand
	}
	return command, nil
}

// firstMatchingCommand returns the first conditional command whose condition holds
func (p *Server) firstMatchingCommand(possibleCommands []skypanel.Command) (skypanel.Command, error) {
	for _, v := range possibleCommands {
		// now... we see which command to use
		if v.If == "" {
			continue
		}
		useThis, err := p.RunCondition(v.If, nil)
		if err != nil {
			p.Log(logging.Error, "error starting server %s: %s", p.ID(), err)
			p.RunningEnvironment.DisplayToConsole(true, " Failed to start server\n")
			return skypanel.Command{}, err
		}
		if useThis {
			return v, nil
		}
	}
	return skypanel.Command{}, nil
}

// startKeepAlive sends the keep-alive command on its interval until stopKeepAlive. Each run
// has its own ticker and stop channel: a shared unbuffered channel blocked the exit handler
// forever once keep-alive was turned off between runs.
func (p *Server) startKeepAlive() {
	dur, err := time.ParseDuration(p.KeepAlive.Frequency)
	if err != nil || dur <= 0 {
		p.RunningEnvironment.DisplayToConsole(true, " Failed to enable keep-alive: invalid frequency %q", p.KeepAlive.Frequency)
		return
	}

	stop := make(chan struct{})
	p.keepAliveMu.Lock()
	previous := p.keepAliveStop
	p.keepAliveStop = stop
	p.keepAliveMu.Unlock()
	if previous != nil {
		close(previous)
	}

	command := p.KeepAlive.Command
	go func() {
		ticker := time.NewTicker(dur)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = p.RunningEnvironment.ExecuteInMainProcess(command)
			}
		}
	}()
}

// stopKeepAlive ends the keep-alive sender of the current run, if there is one
func (p *Server) stopKeepAlive() {
	p.keepAliveMu.Lock()
	stop := p.keepAliveStop
	p.keepAliveStop = nil
	p.keepAliveMu.Unlock()
	if stop != nil {
		close(stop)
	}
}

// Stop Stops the program.
// This will also stop the environment it is ran in.
func (p *Server) Stop() error {
	var err error
	if r, err := p.IsRunning(); !r || err != nil {
		return err
	}

	// still running from before a daemon restart: reconnect first, so the exit that follows
	// is seen (crash handling, restart, Restart's wait) and a stop command can be typed
	_ = p.Reattach()

	p.stopRequested.Store(true)
	p.Log(logging.Info, "Stopping server %s", p.ID())
	if p.Execution.StopCode != 0 {
		err = p.RunningEnvironment.SendCode(p.Execution.StopCode)
	} else {
		err = p.RunningEnvironment.ExecuteInMainProcess(p.Execution.StopCommand)
	}
	if err != nil {
		p.Log(logging.Error, "Error stopping server: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to stop server\n")
	} else {
		p.RunningEnvironment.DisplayToConsole(true, "Server was told to stop\n")
	}
	return err
}

// Kill Kills the program.
// This will also stop the environment it is ran in.
func (p *Server) Kill() (err error) {
	_ = p.Reattach()
	p.stopRequested.Store(true)
	p.Log(logging.Info, "Killing server %s", p.ID())
	err = p.RunningEnvironment.Kill()
	if err != nil {
		p.Log(logging.Error, "Error killing server: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to kill server\n")
	} else {
		p.RunningEnvironment.DisplayToConsole(true, "Server killed\n")
	}
	return
}

// Create Creates any files needed for the program.
// This includes creating the environment.
func (p *Server) Create() (err error) {
	p.Log(logging.Info, "Creating server %s", p.ID())
	p.RunningEnvironment.DisplayToConsole(true, "Allocating server\n")
	err = p.RunningEnvironment.Create()
	if err != nil {
		p.Log(logging.Error, "Error creating server: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to create server\n")
	} else {
		p.RunningEnvironment.DisplayToConsole(true, "Server allocated\n")
	}

	return
}

// Destroy Destroys the server.
// This will delete the server, environment, and any files related to it.
func (p *Server) Destroy() (err error) {
	if err := p.IsIdle(); err != nil {
		return err
	}

	p.Log(logging.Info, "Destroying server %s", p.ID())
	// a start still downloading its image would otherwise create the container afterwards
	p.RunningEnvironment.CancelStart()

	p.Log(logging.Debug, "Stopping scheduler")
	if p.Scheduler != nil && p.Scheduler.IsRunning() {
		p.Scheduler.Stop()
	}

	p.Log(logging.Debug, "Starting uninstall processes")
	// the server is deleted either way: a failed uninstall step is logged and the environment
	// still goes, or a broken template would leave a server that can never be deleted
	if uninstallErr := p.runUninstall(); uninstallErr != nil {
		p.Log(logging.Error, uninstallErrorFmt, uninstallErr)
		p.RunningEnvironment.DisplayToConsole(true, uninstallFailedMsg)
	}

	p.Log(logging.Debug, "Deleting environment")
	err = p.RunningEnvironment.Delete()
	if err != nil {
		p.Log(logging.Error, uninstallErrorFmt, err)
		p.RunningEnvironment.DisplayToConsole(true, uninstallFailedMsg)
	}

	return
}

// runUninstall runs the template's uninstall steps
func (p *Server) runUninstall() error {
	process, err := GenerateProcess(p.Uninstallation, p.RunningEnvironment, p.DataToMap(), p.Execution.EnvironmentVariables)
	if err != nil {
		return err
	}
	return process.Run(p)
}

func (p *Server) Install() error {
	if !p.installRunning.CompareAndSwap(false, true) {
		return skypanel.ErrServerRunning
	}
	defer p.installRunning.Store(false)
	// a repository being unpacked into the folder must not be mixed with the template's files
	if p.githubInstallRunning() {
		return ErrGitHubInstalling
	}

	if err := p.IsIdle(); err != nil {
		return err
	}
	if err := p.checkEnvironmentAllowed(); err != nil {
		return err
	}
	if err := p.checkNodeDiskForInstall(); err != nil {
		return err
	}

	p.GetEnvironment().SetInstalling(true)
	defer p.GetEnvironment().SetInstalling(false)

	p.Log(logging.Info, "Installing server %s", p.ID())
	r, err := p.IsRunning()
	if err != nil {
		p.Log(logging.Error, "Error checking server status: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Error on checking to see if server is running\n")
		return err
	}

	if r {
		err = p.Stop()
	}

	if err != nil {
		p.Log(logging.Error, "Error stopping server: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to stop server\n")
		return err
	}

	p.RunningEnvironment.DisplayToConsole(true, "Installing server\n")

	err = os.MkdirAll(p.RunningEnvironment.GetRootDirectory(), 0755)
	if err != nil && !os.IsExist(err) {
		p.Log(logging.Error, "Error creating server directory: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to create server directory\n")
		return err
	}

	if len(p.Installation) > 0 {
		var process OperationProcess

		data := p.DataToMap()
		process, err = GenerateProcess(p.Installation, p.RunningEnvironment, data, p.Execution.EnvironmentVariables)
		if err != nil {
			p.Log(logging.Error, "Error installing server: %s", err)
			p.RunningEnvironment.DisplayToConsole(true, "Failed to install server\n")
			return err
		}

		err = process.Run(p)
		if err != nil {
			p.Log(logging.Error, "Error installing server: %s", err)
			p.RunningEnvironment.DisplayToConsole(true, "Failed to install server\n")
			return err
		}
	}

	p.RunningEnvironment.DisplayToConsole(true, "Server installed\n")
	return nil
}

func (p *Server) IsRunning() (bool, error) {
	return p.RunningEnvironment.IsRunning()
}

func (p *Server) Execute(command string) (err error) {
	_ = p.Reattach()
	err = p.RunningEnvironment.ExecuteInMainProcess(command)
	return
}

func (p *Server) SetEnvironment(environment *skypanel.Environment) (err error) {
	p.RunningEnvironment = environment
	return
}

func (p *Server) ID() string {
	return p.Identifier
}

func (p *Server) GetEnvironment() *skypanel.Environment {
	return p.RunningEnvironment
}

func (p *Server) SetAutoStart(isAutoStart bool) (err error) {
	p.Execution.AutoStart = isAutoStart
	return
}

func (p *Server) IsAutoStart() (isAutoStart bool) {
	isAutoStart = p.Execution.AutoStart
	return
}

func (p *Server) Save() (err error) {
	p.Log(logging.Info, "Saving server %s", p.ID())

	safeID, err := validateServerID(p.ID())
	if err != nil {
		return
	}
	file := filepath.Join(config.ServersFolder.Value(), safeID+".json")

	if err = p.valid(); err != nil {
		p.Log(logging.Error, "Server %s contained invalid data, this server is.... broken", p.Identifier)
		// we can't even reload from disk....
		// so, puke back, and for now we'll handle it later
		return err
	}

	var data []byte
	data, err = json.MarshalIndent(p, "", "  ")
	if err != nil {
		return
	}

	err = writeFileAtomic(file, data, 0664)
	return
}

// limitVariables are the resources an administrator sets for a server
var limitVariables = map[string]bool{"memory": true, "cpu": true, "io": true, "disk": true, "swap": true, "ip": true}

// IsAdminOnlyVariable is true for the variables that hold the server's limits, its address and
// its ports. Only an administrator changes them, even when the template lets the owner edit
// them: memory -1 left the container without a memory cap, and a port of the owner's choosing
// took another customer's port.
func IsAdminOnlyVariable(key string, variable skypanel.Variable) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if limitVariables[lower] || IsPortVariable(key) {
		return true
	}
	return strings.HasSuffix(lower, "port") && variable.Type.Type == "integer"
}

func (p *Server) isMinecraft() bool {
	return p.Type.Type == "minecraft" || p.Type.Type == "minecraft-java" || p.Query.Type == "minecraft"
}

func (p *Server) EditData(data map[string]interface{}, asAdmin bool) (err error) {
	for k, v := range data {
		var elem skypanel.Variable

		if _, ok := p.Variables[k]; ok {
			elem = p.Variables[k]
		}
		if !asAdmin && (!elem.UserEditable || IsAdminOnlyVariable(k, elem)) {
			if p.isMinecraft() && (k == "jvmArgs" || k == "aikar") {
				elem.UserEditable = true
			} else {
				continue
			}
		}

		elem.Value = v
		if p.isMinecraft() && (k == "jvmArgs" || k == "aikar") {
			elem.UserEditable = true
		}

		p.Variables[k] = elem
	}

	err = p.Save()
	return
}

func (p *Server) GetData() map[string]skypanel.Variable {
	return p.Variables
}

func (p *Server) GetNetwork() string {
	data := p.GetData()
	ip := "0.0.0.0"
	port := "0"

	if ipData, ok := data["ip"]; ok {
		ip = cast.ToString(ipData.Value)
	}

	if portData, ok := data["port"]; ok {
		port = cast.ToString(portData.Value)
	}

	return ip + ":" + port
}

func (p *Server) afterExit(exitCode int) {
	p.stopKeepAlive()

	graceful := exitCode == p.Execution.ExpectedExitCode
	// a stop or kill someone asked for is not a crash, whatever exit code it ends with
	requested := p.stopRequested.Swap(false)
	crashed := !graceful && !requested
	p.exitHandled.Store(true)
	// a server that ran fine for a while before crashing starts a fresh count, so crashes a
	// week apart do not use up its automatic restarts
	if !crashed || p.ranLongerThan(crashCounterResetAfter) {
		p.CrashCounter = 0
	}
	autoRestart := crashed && p.Execution.AutoRestartFromCrash && p.CrashCounter < config.CrashLimit.Value()
	if autoRestart {
		p.CrashCounter++
	}
	if crashed {
		p.RunningEnvironment.DisplayToConsole(true, "Server crashed (exit code %d)\n", exitCode)
		report := p.recordCrash(exitCode, autoRestart)
		p.notifyCrash(report)
		restartText := services.NotificationText("no")
		if autoRestart {
			restartText = services.NotificationText("yes")
		}
		name, id := p.displayName(), p.ID()
		go func() {
			_ = services.GetDiscordService().SendAlert(services.NotificationText("crashAlert.title"),
				services.NotificationText("crashAlert.description", name, exitCode),
				[]services.DiscordEmbedField{
					{Name: services.NotificationText("field.server"), Value: name, Inline: true},
					{Name: "ID", Value: id, Inline: true},
					{Name: services.NotificationText("field.autoRestart"), Value: restartText, Inline: true},
				})
		}()
	}

	mapping := p.DataToMap()
	mapping["success"] = graceful
	mapping["exitCode"] = exitCode

	processes, err := GenerateProcess(p.Execution.PostExecution, p.RunningEnvironment, mapping, p.Execution.EnvironmentVariables)
	if err != nil {
		p.Log(logging.Error, "Error running post processing for server %s: %s", p.ID(), err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to run post-execution steps\n")
		return
	}
	p.RunningEnvironment.DisplayToConsole(true, "Running post-execution steps\n")
	p.Log(logging.Info, "Running post execution steps: %s", p.ID())

	// the conditions see them too: "if": "!success" runs a step only after a crash
	err = processes.RunWith(p, map[string]interface{}{"success": graceful, "exitCode": exitCode})
	if err != nil {
		p.Log(logging.Error, "Error running post processing for server: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to run post-execution steps\n")
		return
	}

	if (graceful && !requested && p.Execution.AutoRestartFromGraceful) || autoRestart {
		StartViaService(p)
	}
}

func (p *Server) GetItem(name string) (*FileData, error) {
	info, err := p.GetFileServer().Stat(name)
	if err != nil {
		return nil, err
	}

	if info.IsDir() {
		return &FileData{FileList: p.listDirectory(name)}, nil
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	file, err := p.GetFileServer().Open(name)
	if err != nil {
		return nil, err
	}
	return &FileData{Contents: file, ContentLength: info.Size(), Name: info.Name()}, nil
}

// listDirectory lists a folder for the file manager: ".." first (outside the root), then
// folders, then files, alphabetically
func (p *Server) listDirectory(name string) []skypanel.FileDesc {
	fileList, _ := p.GetFileServer().ReadDir(name)
	var fileNames []skypanel.FileDesc
	offset := 0
	if name == "" || name == "." || name == "/" {
		fileNames = make([]skypanel.FileDesc, len(fileList))
	} else {
		fileNames = make([]skypanel.FileDesc, len(fileList)+1)
		fileNames[0] = skypanel.FileDesc{
			Name: "..",
			File: false,
		}
		offset = 1
	}

	// validate any symlinks are valid

	for i, file := range fileList {
		newFile, ok := p.describeFile(name, file)
		if !ok {
			continue
		}
		fileNames[i+offset] = newFile
	}
	// Ordenar (carpetas primero, luego archivos, y alfabéticamente)
	sort.Slice(fileNames, func(i, j int) bool {
		return fileDescLess(fileNames[i], fileNames[j])
	})
	return fileNames
}

// describeFile builds the listing entry for one file; ok is false when a regular file
// cannot be stat'ed, which leaves its slot empty as before
func (p *Server) describeFile(dir string, file fs.DirEntry) (skypanel.FileDesc, bool) {
	newFile := skypanel.FileDesc{
		Name: file.Name(),
		File: !file.IsDir(),
	}

	if !file.IsDir() && file.Type()&os.ModeSymlink == 0 {
		infoData, err := p.GetFileServer().Stat(filepath.Join(dir, file.Name()))
		if err != nil {
			return newFile, false
		}
		newFile.Size = infoData.Size()
		newFile.Modified = infoData.ModTime().Unix()
		newFile.Extension = filepath.Ext(file.Name())
	}
	return newFile, true
}

func fileDescLess(a, b skypanel.FileDesc) bool {
	// ".." siempre de primero
	if a.Name == ".." {
		return true
	}
	if b.Name == ".." {
		return false
	}

	// Si uno es carpeta y el otro archivo, la carpeta va primero
	if a.File != b.File {
		return !a.File
	}

	// Si ambos son del mismo tipo, orden alfabético sin distinguir mayúsculas
	return strings.ToLower(a.Name) < strings.ToLower(b.Name)
}

func (p *Server) ArchiveItems(sourceFiles []string, destination string) error {
	// an existing destination is refused by Compress itself, inside the server folder
	if err := p.CheckDiskSpace(false); err != nil {
		return err
	}
	defer p.ForgetDiskUsage()
	err := files.CompressLimited(p.GetFileServer(), destination, sourceFiles, p.DiskWriter)
	if errors.Is(err, files.ErrFileExists) {
		return skypanel.ErrFileExists
	}
	return err
}

func (p *Server) Extract(source, destination string) error {
	if err := p.CheckDiskSpace(false); err != nil {
		return err
	}
	defer p.ForgetDiskUsage()
	return files.ExtractLimited(p.GetFileServer(), source, destination, "*", false, p.DiskWriter)
}

const (
	backupIdle int32 = iota
	backupRunning
	restoreRunning
)

// AutoBackupPrefix starts the file name of every backup made by a scheduled task, so
// retention only ever removes those and never a backup somebody made by hand
const AutoBackupPrefix = "auto-"

// failedBackupPrefix names the mark left for a backup made by hand whose archive could not be
// written. The panel listed that backup as soon as it was asked for; the mark tells it to drop
// the entry, which has no file behind it. It is hidden, so it is never listed as a backup.
const failedBackupPrefix = ".failed-"

// partialBackupPrefix names an archive while it is being written
const partialBackupPrefix = ".partial-"

// BackupFailedLocation is the Location the backup list gives a backup marked as failed
const BackupFailedLocation = "failed"

// BackupsOffsiteHeader is set on the node's backup list, to BackupsOffsiteUnavailable, when
// the bucket is set up but could not be listed: the copies only the bucket has are missing
// from that list, and the panel must not take them for deleted. An older node never sets it.
const (
	BackupsOffsiteHeader      = "X-Backups-Offsite"
	BackupsOffsiteUnavailable = "unavailable"
)

// StartBackup begins a backup and returns its file name straight away; the archive is
// written in the background and the console reports when it is done
func (p *Server) StartBackup() (string, error) {
	fileName, file, err := p.beginBackup("")
	if err != nil {
		return "", err
	}
	go p.finishBackup(file)
	return fileName, nil
}

// AutoBackupOptions is what a scheduled task's backup step asks for
type AutoBackupOptions struct {
	// Keep is how many automatic backups stay on the node
	Keep int
	// TaskID names the task in the file name; without it the backup is never uploaded, since
	// no task could recognise it as its own in the bucket
	TaskID string
	// Offsite is how often a run uploads its backup
	Offsite OffsiteFrequency
	// OffsiteKeep is how many of the task's copies stay in the bucket; 0 deletes none
	OffsiteKeep int
	// Now is the time of the run, time.Now when nil
	Now func() time.Time
}

// RunAutoBackup backs the server up for a scheduled task. It waits for the archive, so the
// task's next step sees it finished, then keeps only the newest Keep automatic backups and,
// when the task's frequency says so, copies this one off-site in the background.
func (p *Server) RunAutoBackup(opts AutoBackupOptions) (string, error) {
	prefix := AutoBackupPrefix
	if opts.TaskID != "" {
		// the id becomes part of a path, so a task file edited by hand must not reach outside
		// the backup folder
		if !taskIDPattern.MatchString(opts.TaskID) {
			return "", fmt.Errorf("invalid task id %q", opts.TaskID)
		}
		prefix = taskBackupPrefix(opts.TaskID)
	}
	fileName, file, err := p.beginBackup(prefix)
	if err != nil {
		return "", err
	}
	if !p.finishBackup(file) {
		return "", errors.New("backup failed")
	}
	if err := p.pruneAutoBackups(opts.Keep); err != nil {
		p.Log(logging.Error, "Error removing old automatic backups: %s", err)
	}
	p.copyTaskBackupOffsite(fileName, file, opts)
	return fileName, nil
}

func (p *Server) beginBackup(prefix string) (fileName, file string, err error) {
	if !p.backupState.CompareAndSwap(backupIdle, backupRunning) {
		return "", "", skypanel.ErrBackupInProgress
	}

	p.RunningEnvironment.DisplayToConsole(true, "Backing up server")
	backupDirectory := p.GetBackupDirectory()
	if err = os.MkdirAll(backupDirectory, 0755); err != nil {
		p.endBackup(false)
		return "", "", err
	}

	backupID, err := uuid.NewV4()
	if err != nil {
		p.endBackup(false)
		return "", "", err
	}
	fileName = prefix + backupID.String() + ".tar.gz"
	return fileName, path.Join(backupDirectory, fileName), nil
}

// finishBackup writes the archive and reports the result. It never uploads: a backup made by
// hand stays on the node, and a scheduled one is copied off-site by its caller when due.
func (p *Server) finishBackup(file string) bool {
	err := p.writeArchive(file)
	if err != nil {
		p.Log(logging.Error, "Error creating backup file: %s", err)
		p.RunningEnvironment.DisplayToConsole(true, "Failed to create backup file")
		// only the panel's list of backups made by hand has an entry to drop; a scheduled
		// task reports its failure itself
		if !strings.HasPrefix(filepath.Base(file), AutoBackupPrefix) {
			p.markBackupFailed(file)
		}
	}
	p.endBackup(err == nil)
	return err == nil
}

// markBackupFailed leaves the mark FailedBackups reports for the backup written to file
func (p *Server) markBackupFailed(file string) {
	mark := filepath.Join(filepath.Dir(file), failedBackupPrefix+filepath.Base(file))
	if err := os.WriteFile(mark, nil, 0600); err != nil {
		p.Log(logging.Error, "Error marking the backup %s as failed: %s", filepath.Base(file), err)
	}
}

// FailedBackups lists the backups made by hand whose archive could not be written, until
// DeleteBackup removes them
func (p *Server) FailedBackups() ([]string, error) {
	entries, err := os.ReadDir(p.GetBackupDirectory())
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	failed := make([]string, 0)
	for _, entry := range entries {
		if name, ok := strings.CutPrefix(entry.Name(), failedBackupPrefix); ok && !entry.IsDir() {
			failed = append(failed, name)
		}
	}
	return failed, nil
}

// writeArchive compresses the server's files under a hidden name and moves the archive into
// place once it is complete, so a half-written backup is never listed, downloaded or
// restored. The hidden name keeps the .tar.gz ending because the format is picked from it.
func (p *Server) writeArchive(file string) error {
	partial := filepath.Join(filepath.Dir(file), partialBackupPrefix+filepath.Base(file))
	err := files.CompressServer(p.GetFileServer(), partial)
	if err == nil {
		err = os.Rename(partial, file)
	}
	if err != nil {
		_ = os.Remove(partial)
	}
	return err
}

// offsiteTimeout bounds one transfer to or from the bucket
const offsiteTimeout = 2 * time.Hour

// endBackup ends a backup, telling the console, the owner's channels and Discord how it went
func (p *Server) endBackup(success bool) {
	p.endBackupQuiet(success)
	p.alertBackup(success)
}

// endBackupQuiet ends a backup telling only the console. The periodic copy alerts by itself,
// and only on a failure of a server still loaded: one every few hours on every server would
// otherwise bury the alerts that matter.
func (p *Server) endBackupQuiet(success bool) {
	p.backupState.Store(backupIdle)
	if success {
		p.RunningEnvironment.DisplayToConsole(true, "Backup complete")
		return
	}
	p.RunningEnvironment.DisplayToConsole(true, "Backup failed")
}

// alertBackup tells the owner's channels and the admin's Discord how a backup went
func (p *Server) alertBackup(success bool) {
	serverName := p.Server.Display
	if serverName == "" {
		serverName = p.ID()
	}
	p.notifyBackup(success)
	status := services.NotificationText("backupAlert.statusSuccess")
	if !success {
		status = services.NotificationText("backupAlert.statusFailed")
	}
	_ = services.GetDiscordService().SendBackupAlert(serverName, p.ID(), status, success)
}

// ListBackups returns the server's finished backups, on the node and in the bucket, newest
// first
func (p *Server) ListBackups() ([]skypanel.BackupFile, error) {
	result, _, err := p.ListBackupsChecked()
	return result, err
}

// ListBackupsChecked is ListBackups that also says whether the bucket part of the list is
// there: bucketListed is false only when off-site backups are set up but the bucket could not
// be listed, so the copies only the bucket has are missing from the result.
func (p *Server) ListBackupsChecked() (result []skypanel.BackupFile, bucketListed bool, err error) {
	result, err = p.listLocalBackups()
	if err != nil {
		return nil, false, err
	}
	result, bucketListed = p.mergeOffsite(result)
	sortNewestFirst(result)
	return result, bucketListed, nil
}

// listLocalBackups returns the finished backups in the server's backup folder, in no order
func (p *Server) listLocalBackups() ([]skypanel.BackupFile, error) {
	entries, err := os.ReadDir(p.GetBackupDirectory())
	if os.IsNotExist(err) {
		return []skypanel.BackupFile{}, nil
	}
	if err != nil {
		return nil, err
	}

	result := make([]skypanel.BackupFile, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".tar.gz") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		result = append(result, skypanel.BackupFile{FileName: name, Size: info.Size(), ModTime: info.ModTime(), Location: "local"})
	}
	return result, nil
}

func sortNewestFirst(backups []skypanel.BackupFile) {
	sort.Slice(backups, func(i, j int) bool { return backups[i].ModTime.After(backups[j].ModTime) })
}

// mergeOffsite adds the backups only the bucket still has and marks the ones in both places.
// If the bucket cannot be listed the local list is returned as it is, with listed false.
func (p *Server) mergeOffsite(local []skypanel.BackupFile) (merged []skypanel.BackupFile, listed bool) {
	if !bucket.Configured() {
		return local, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	remote, err := bucket.List(ctx, p.ID())
	if err != nil {
		p.Log(logging.Error, "Error listing off-site backups: %s", err)
		return local, false
	}
	index := make(map[string]int, len(local))
	for i, b := range local {
		index[b.FileName] = i
	}
	for _, object := range remote {
		if i, ok := index[object.FileName]; ok {
			local[i].Location = "both"
			continue
		}
		local = append(local, skypanel.BackupFile{FileName: object.FileName, Size: object.Size, ModTime: object.ModTime, Location: "offsite"})
	}
	return local, true
}

// pruneAutoBackups deletes the oldest automatic backups on the node beyond the newest keep.
// The bucket keeps its own history, pruned on its own count, so only local copies are counted
// and deleted here.
func (p *Server) pruneAutoBackups(keep int) error {
	if keep < 1 {
		return nil
	}
	backups, err := p.listLocalBackups()
	if err != nil {
		return err
	}
	sortNewestFirst(backups)
	kept := 0
	for _, b := range backups {
		if !strings.HasPrefix(b.FileName, AutoBackupPrefix) {
			continue
		}
		kept++
		if kept > keep {
			if err := p.deleteLocalBackup(b.FileName); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteBackup removes a backup everywhere it is, on the node and in the bucket, as a user
// asks from the panel
func (p *Server) DeleteBackup(fileName string) error {
	if err := p.deleteLocalBackup(fileName); err != nil {
		return err
	}
	if bucket.Configured() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := bucket.Delete(ctx, p.ID(), fileName); err != nil {
			p.Log(logging.Error, "Error deleting off-site backup %s: %s", fileName, err)
		}
	}
	return nil
}

// deleteLocalBackup removes the backup's file on the node, and its failed mark, leaving any
// copy in the bucket alone
func (p *Server) deleteLocalBackup(fileName string) error {
	if !filepath.IsLocal(fileName) {
		return fmt.Errorf("invalid backup file name: %s", fileName)
	}
	backupDirectory := p.GetBackupDirectory()
	if backupDirectory == "" {
		return skypanel.ErrSettingNotConfigured("backupDirectory")
	}

	backupFile := path.Join(backupDirectory, path.Base(fileName))

	err := os.Remove(backupFile)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	// a backup that failed has only its mark
	err = os.Remove(path.Join(backupDirectory, failedBackupPrefix+path.Base(fileName)))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// locateBackup finds the backup to restore and whether it must first be fetched from off-site
// storage. A missing backup must stop the restore: it deletes every server file before
// extracting, so going on would leave the server empty
func (p *Server) locateBackup(fileName string) (backupFile string, fetchOffsite bool, err error) {
	backupFile = filepath.Join(p.GetBackupDirectory(), path.Base(fileName))
	if _, err = os.Stat(backupFile); err != nil {
		if !os.IsNotExist(err) {
			return "", false, err
		}
		// the local copy is gone (a new disk, say): the bucket may still have it
		if !p.inBucket(path.Base(fileName)) {
			return "", false, skypanel.ErrFileNotFound
		}
		return backupFile, true, nil
	}
	return backupFile, false, nil
}

// inBucket tells whether the bucket holds the backup; a bucket that is off or cannot be listed
// does not
func (p *Server) inBucket(fileName string) bool {
	if !bucket.Configured() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	objects, err := bucket.List(ctx, p.ID())
	if err != nil {
		p.Log(logging.Error, "Error listing off-site backups: %s", err)
		return false
	}
	for _, o := range objects {
		if o.FileName == fileName {
			return true
		}
	}
	return false
}

func (p *Server) StartRestore(fileName string) error {
	if !filepath.IsLocal(fileName) {
		return fmt.Errorf("invalid backup file name: %s", fileName)
	}
	// never restore under a running server or another backup/restore
	if err := p.IsIdle(); err != nil {
		return err
	}

	backupFile, fetchOffsite, err := p.locateBackup(fileName)
	if err != nil {
		return err
	}

	if !p.backupState.CompareAndSwap(backupIdle, restoreRunning) {
		return skypanel.ErrBackupInProgress
	}

	c := make(chan bool)
	go func(d chan bool) {
		r := <-d
		p.backupState.Store(backupIdle)
		if r {
			p.RunningEnvironment.DisplayToConsole(true, "Restore complete")
		} else {
			p.RunningEnvironment.DisplayToConsole(true, "Restore failed")
		}
	}(c)

	p.RunningEnvironment.DisplayToConsole(true, "Restoring server")

	go func(source string, d chan bool) {
		success := false
		defer func() {
			d <- success
		}()

		if fetchOffsite {
			// fetched before anything is touched, so a failed download leaves the server as it was
			p.RunningEnvironment.DisplayToConsole(true, "Downloading backup from off-site storage")
			cfg, _ := offsite.FromSettings()
			ctx, cancel := context.WithTimeout(context.Background(), offsiteTimeout)
			err := os.MkdirAll(filepath.Dir(source), 0755)
			if err == nil {
				err = offsite.Download(ctx, cfg, p.ID(), filepath.Base(source), source)
			}
			cancel()
			if err != nil {
				p.Log(logging.Error, "Error downloading off-site backup: %s", err)
				p.RunningEnvironment.DisplayToConsole(true, "Off-site download failed: %s", err)
				return
			}
		}

		archive, err := os.Open(source)
		if err != nil {
			p.Log(logging.Error, "Error opening backup: %s", err)
			return
		}
		defer utils.Close(archive)

		// read the whole archive before deleting anything: an unreadable backup, or one with
		// an entry the extraction would refuse, must fail here, not after the server's files
		// are gone
		singleRoot, err := files.DetermineIfSingleRoot(context.Background(), source, archive)
		if err == nil {
			_, err = archive.Seek(0, io.SeekStart)
		}
		if err == nil {
			err = files.CheckArchive(archive, source, singleRoot)
		}
		if err != nil {
			p.Log(logging.Error, "Error reading backup: %s", err)
			p.RunningEnvironment.DisplayToConsole(true, "Backup file cannot be read: %s", err)
			return
		}

		// keep the files about to be replaced, so the restore itself can be undone; without
		// that safety net the restore does not go ahead
		if err = p.writeRestorePoint(RestoreReasonRestore); err != nil {
			return
		}
		if _, err = archive.Seek(0, io.SeekStart); err != nil {
			p.Log(logging.Error, "Error reading backup: %s", err)
			return
		}

		// Check if any files exist, as remove all errors if its empty
		existingFiles, err := p.GetFileServer().Glob("*")
		if err != nil {
			p.Log(logging.Error, "Error globbing files: %s", err)
			return
		}

		for _, existingFile := range existingFiles {
			file, err := p.GetFileServer().Stat(existingFile)
			if err != nil {
				p.Log(logging.Error, "Error deleting files: %s", err)
				return
			}

			if file.IsDir() {
				err = p.GetFileServer().RemoveAll(existingFile)
			} else {
				err = p.GetFileServer().Remove(existingFile)
			}

			if err != nil {
				p.Log(logging.Error, "Error deleting files: %s", err)
				return
			}
		}

		// Extract needs the archive inside the file server; backups live outside it, so the
		// opened archive is extracted through the server's file server instead
		err = files.ExtractReader(p.GetFileServer(), archive, source, "", "*", true)
		if err != nil {
			p.Log(logging.Error, "Error restoring files: %s", err)
			p.RunningEnvironment.DisplayToConsole(true, "Failed to restore files: %s", err)
			return
		}
		success = true
	}(backupFile, c)

	return nil
}

func (p *Server) GetBackup(fileName string) (*FileData, error) {
	if !filepath.IsLocal(fileName) {
		return nil, fmt.Errorf("invalid backup file name: %s", fileName)
	}
	backupFile := filepath.Join(p.GetBackupDirectory(), path.Base(fileName))

	info, err := os.Stat(backupFile)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return &FileData{ContentLength: info.Size(), Name: info.Name()}, nil
}

func (p *Server) GetBackupFile(fileName string) (*FileData, error) {
	if !filepath.IsLocal(fileName) {
		return nil, fmt.Errorf("invalid backup file name: %s", fileName)
	}
	backupFile := filepath.Join(p.GetBackupDirectory(), path.Base(fileName))

	file, err := os.Open(backupFile)
	if os.IsNotExist(err) {
		if cfg, ok := offsite.FromSettings(); ok {
			// streamed straight from the bucket; the caller closes it
			reader, size, remoteErr := offsite.Open(context.Background(), cfg, p.ID(), fileName)
			if remoteErr == nil {
				return &FileData{Contents: reader, ContentLength: size, Name: path.Base(fileName)}, nil
			}
		}
	}
	if err != nil {
		return nil, err
	}

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	return &FileData{Contents: file, ContentLength: info.Size(), Name: info.Name()}, nil
}

func (p *Server) valid() error {
	// we need a type at least, this is a safe check
	if p.Type.Type == "" {
		return ErrServerTypeRequired
	}

	if p.Environment.Type == "" {
		return ErrEnvironmentTypeRequired
	}

	return nil
}

func (p *Server) Log(l *log.Logger, format string, obj ...interface{}) {
	msg := fmt.Sprintf("[%s] ", p.ID()) + format
	l.Printf(msg, obj...)
}

func (p *Server) RunCondition(condition string, extraData map[string]interface{}) (bool, error) {
	data := map[string]interface{}{
		conditions.VariableEnv:      p.RunningEnvironment.Type,
		conditions.VariableServerID: p.ID(),
	}

	for k, v := range extraData {
		data[k] = v
	}

	if p.Variables != nil {
		for k, v := range p.Variables {
			data[k] = v.Value
		}
	}

	return conditions.ResolveIf(condition, data, CreateFunctions(p.GetEnvironment()))
}

func (p *Server) GetFileServer() files.FileServer {
	return p.fileServer
}

func (p *Server) SetFileServer(fs files.FileServer) {
	p.fileServer = fs
}

func (p *Server) IsBackingUp() bool {
	return p.backupState.Load() == backupRunning
}

func (p *Server) IsRestoring() bool {
	return p.backupState.Load() == restoreRunning
}

func (p *Server) IsIdle() error {
	if p.IsRestoring() || p.IsBackingUp() {
		return skypanel.ErrBackupInProgress
	}

	r, _ := p.GetEnvironment().IsRunning()
	if r {
		return skypanel.ErrServerRunning
	}

	if p.GetEnvironment().IsInstalling() {
		return skypanel.ErrServerRunning
	}

	return nil
}

func (p *Server) GetBackupDirectory() string {
	return filepath.Join(config.BackupsFolder.Value(), p.ID())
}

// startFailureReason keeps the part of a start error that tells the owner what is wrong. Docker
// wraps a missing program in several layers ("failed to create task for container: ... OCI
// runtime create failed: ... exec: "x": executable file not found in $PATH: unknown"), and
// only the exec part is useful.
func startFailureReason(err error) string {
	msg := strings.TrimPrefix(err.Error(), "Error response from daemon: ")
	if i := strings.Index(msg, "exec: "); i >= 0 {
		msg = strings.TrimSuffix(msg[i+len("exec: "):], ": unknown")
	}
	return msg
}
