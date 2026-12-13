// Command blockparty is Block Party, a home game server panel.
//
// It runs, in one program:
//   - the server manager, which installs, runs and updates game servers;
//   - the web panel (HTTPS, port 8443 by default);
//   - the console server list: built-in DNS plus the menu that lets Xbox,
//     PlayStation and Switch players join.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works even without the system's time zone files

	"github.com/ScottSchneck/block-party/internal/auth"
	"github.com/ScottSchneck/block-party/internal/consolejoin"
	"github.com/ScottSchneck/block-party/internal/notify"
	"github.com/ScottSchneck/block-party/internal/offsite"
	"github.com/ScottSchneck/block-party/internal/outside"
	"github.com/ScottSchneck/block-party/internal/serverlist"
	"github.com/ScottSchneck/block-party/internal/servers"
	"github.com/ScottSchneck/block-party/internal/signalfront"
	"github.com/ScottSchneck/block-party/internal/web"
	"github.com/ScottSchneck/block-party/internal/xbox"
	"github.com/df-mc/go-nethernet"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: blockparty [-version]")
		fmt.Fprintln(os.Stderr, "       blockparty reset-password   make a code to set a new owner password")
		flag.PrintDefaults()
	}
	flag.Parse()
	dropRoot()
	if *showVersion {
		fmt.Println("blockparty", version)
		return
	}
	if flag.Arg(0) == "reset-password" {
		os.Exit(resetPassword())
	}

	cfg, err := serverlist.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup problem:", err)
		os.Exit(2)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel})))
	slog.Info("Block Party", "version", version)
	cfg.LogListIP()

	webPort, err := envInt("WEB_PORT", 8443)
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup problem:", err)
		os.Exit(2)
	}
	stopSeconds, err := envInt("STOP_TIMEOUT", 30)
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup problem:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Game servers.
	notifier := notify.New(notify.Options{DataDir: cfg.DataDir})
	var off *offsite.Manager // set below; new backups are copied off-site

	mgr := servers.New(servers.Options{
		Notify: notifier.Send,
		BackupMade: func() {
			if off != nil {
				off.Soon()
			}
		},
		DataDir:     cfg.DataDir,
		DownloadAPI: os.Getenv("BEDROCK_DOWNLOAD_API"),
		Version:     version,
		StopTimeout: time.Duration(stopSeconds) * time.Second,
		ImportDir:   envOr("IMPORT_DIR", "/import"),
		// Where Java servers come from; only changed for testing.
		PaperAPI:       os.Getenv("PAPER_API"),
		AdoptiumAPI:    os.Getenv("ADOPTIUM_API"),
		MojangVersions: os.Getenv("MOJANG_VERSIONS"),
		MojangProfiles: os.Getenv("MOJANG_PROFILES"),
		GeyserAPI:      os.Getenv("GEYSER_API"),
		HangarAPI:      os.Getenv("HANGAR_API"),
		XboxLookup:     os.Getenv("XBOX_LOOKUP"),
		ModrinthAPI:    os.Getenv("MODRINTH_API"),
		PurpurAPI:      os.Getenv("PURPUR_API"),
		FabricMeta:     os.Getenv("FABRIC_META"),
		ForgePromos:    os.Getenv("FORGE_PROMOS"),
		ForgeMaven:     os.Getenv("FORGE_MAVEN"),
		NeoForgeMaven:  os.Getenv("NEOFORGE_MAVEN"),
		CurseForgeAPI:  os.Getenv("CURSEFORGE_API"),
		HytaleOAuth:    os.Getenv("HYTALE_OAUTH"),
		HytaleAccounts: os.Getenv("HYTALE_ACCOUNTS"),
		HytaleSessions: os.Getenv("HYTALE_SESSIONS"),
	})
	if err := mgr.Load(); err != nil {
		slog.Error("could not read the servers folder", "error", err)
		os.Exit(1)
	}
	// Off-site copies of the backups.
	off = offsite.New(offsite.Options{
		DataDir: cfg.DataDir,
		Rclone:  envOr("RCLONE", "rclone"),
		Backups: func() []offsite.LocalBackup {
			var out []offsite.LocalBackup
			for _, b := range mgr.BackupFiles() {
				out = append(out, offsite.LocalBackup{Server: b.Server, Name: b.Name, Path: b.Path, Time: b.Time, Size: b.Size})
			}
			return out
		},
		Note: mgr.BackupNote,
		Live: func(id string) bool { _, ok := mgr.Get(id); return ok },
		Failed: func(title, text string) {
			notifier.Send(notify.Event{Kind: notify.BackupFailed, Title: title, Text: text, Key: "offsite"})
		},
	})
	zone, _ := time.Now().Zone()
	slog.Info("scheduled backups use the container's time zone; set TZ to change it", "timeZone", time.Local.String(), "abbrev", zone, "now", time.Now().Format("15:04"))

	// Consoles on Minecraft 26.70+ only join a server they're handed over to
	// over HTTPS with a trusted certificate. Console joins (Settings) keeps a
	// DuckDNS name and a Let's Encrypt certificate for this container, or
	// CONSOLE_HOSTNAME names one set up by hand; the panel then serves HTTPS
	// in front of each Bedrock server and sends consoles at home there.
	joins := consolejoin.New(consolejoin.Options{
		DataDir:    cfg.DataDir,
		CertPath:   cfg.ConsoleCert,
		KeyPath:    cfg.ConsoleKey,
		HomeIP:     func() string { return cfg.ListIP.String() },
		ManualHost: cfg.ConsoleHost,
		Directory:  os.Getenv("ACME_DIRECTORY"),
	})
	go joins.Run(context.Background())
	front := signalfront.New(cfg.ConsoleCert, cfg.ConsoleKey)
	if cfg.ConsoleHost != "" {
		if !front.HasCert() {
			slog.Warn("CONSOLE_HOSTNAME is set, but its certificate can't be read; consoles on 26.70+ can't join Bedrock servers",
				"hostname", cfg.ConsoleHost, "cert", cfg.ConsoleCert, "key", cfg.ConsoleKey)
		} else {
			slog.Info("consoles at home are sent to Bedrock servers by name, over HTTPS", "hostname", cfg.ConsoleHost, "certificate names", front.Names())
		}
	}
	// Java servers started while this is true put their Geyser behind the
	// front too (servers/geyserhttps.go).
	mgr.SetHTTPSFront(func() bool {
		return (joins.Host() != "" || joins.OutsideHost() != "") && front.HasCert()
	})
	syncFronts := func() {
		targets := map[int]int{}
		if joins.Host() != "" || joins.OutsideHost() != "" {
			for _, j := range mgr.Joinable() {
				switch {
				case j.Bedrock && j.Running:
					targets[servers.SignalingFrontPort(j.Port)] = j.Port
				case j.Running && j.GeyserSignalingPort > 0:
					targets[servers.SignalingFrontPort(j.Port)] = j.GeyserSignalingPort
				}
			}
		}
		front.Sync(targets)
	}
	syncFronts()
	go func() {
		for range time.Tick(3 * time.Second) {
			syncFronts()
		}
	}()

	// The console menu lists the servers the panel runs.
	cfg.PanelServers = func() []serverlist.PanelServer {
		var out []serverlist.PanelServer
		for _, j := range mgr.Joinable() {
			p := serverlist.PanelServer{Name: j.Name, Port: j.Port, Running: j.Running, NetherNetPort: j.NetherNetPort,
				LANVisible: j.LANVisible && j.Bedrock, Players: j.Players, LANPort: j.LANPort}
			if fp := servers.SignalingFrontPort(j.Port); (j.Bedrock || j.GeyserSignalingPort > 0) && front.Ready(fp) {
				p.HTTPSHost, p.OutsideHTTPSHost, p.HTTPSPort = joins.Host(), joins.OutsideHost(), fp
			}
			out = append(out, p)
		}
		return out
	}

	// Players the menu sends to one of our servers show up under "Tried to
	// join" there if they aren't on its allowlist.
	// Friends outside the house.
	lookups := outside.DefaultLookupURLs
	switch v := strings.TrimSpace(os.Getenv("PUBLIC_IP_LOOKUP")); strings.ToLower(v) {
	case "":
	case "off", "none":
		lookups = nil
	default:
		lookups = strings.Split(v, ",")
	}
	dnsPort := 0
	if cfg.DNSEnabled {
		dnsPort = cfg.DNSPort
	}
	out := outside.New(outside.Options{
		DataDir:  cfg.DataDir,
		LocalIP:  cfg.ListIP,
		ListPort: cfg.ListPort,
		ListUDPPorts: func() [2]int {
			if !cfg.NetherNet {
				return [2]int{}
			}
			return [2]int{int(cfg.RTCPortMin), int(cfg.RTCPortMax)}
		}(),
		DNSPort:    dnsPort,
		StaticIP:   cfg.PublicIP,
		LookupURLs: lookups,
		GatewayURL: os.Getenv("UPNP_GATEWAY"),
		Servers: web.OutsideServers(mgr, func(port int) int {
			if joins.OutsideName() == "" {
				return 0
			}
			return servers.SignalingFrontPort(port)
		}),
	})
	// The name for friends outside follows this home's internet address.
	joins.SetPublicIP(func() string {
		if ip := out.Info().IP; ip.IsValid() {
			return ip.String()
		}
		return ""
	})
	// Game servers tell consoles where to connect over NetherNet: here at
	// home, and at the home's internet address while friends outside can
	// join. Set before any server starts.
	mgr.SetHostAddresses(func() servers.HostAddresses {
		h := servers.HostAddresses{Home: cfg.ListIP.String()}
		if i := out.Info(); i.Enabled && i.IP.IsValid() {
			h.Internet = i.IP.String()
		}
		return h
	})
	// With friends outside, work out the internet address before servers
	// start, so they tell consoles outside where to connect.
	if out.Settings().Enabled {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		out.Refresh(c)
		cancel()
	}
	mgr.StartAutoStart()
	mgr.RunBackupSchedule()
	mgr.RunPlayTime()
	mgr.RunMetrics()
	mgr.RunTasks()
	mgr.RunUpdateNotes()
	mgr.RunHytaleKeepAlive()

	// Friends tab: an Xbox account the panel signs in as shows the list to
	// its friends as a joinable world (Settings → Friends outside the house).
	xboxAccount := xbox.New(xbox.Options{
		DataDir: cfg.DataDir,
		World: func() xbox.World {
			return xbox.World{Name: cfg.ListName, Subtitle: cfg.ListSubtitle, MaxPlayers: 30}
		},
	})
	friendsTab := make(chan nethernet.Signaling, 1)
	cfg.FriendsSignaling = friendsTab
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case l := <-xboxAccount.Links():
				// Only the newest connection matters.
				select {
				case <-friendsTab:
				default:
				}
				friendsTab <- l.Signaling
			}
		}
	}()
	if !cfg.NetherNet {
		slog.Warn("NETHERNET is off: friends who join the server list from the Xbox Friends tab can't connect")
	}

	cfg.OutsideInfo = func() serverlist.Outside {
		i := out.Info()
		return serverlist.Outside{Enabled: i.Enabled, Host: i.Host, IP: i.IP, Consoles: i.Consoles, Open: i.Open}
	}

	cfg.OnPick = func(gamertag, xuid string, verified bool, address string, port uint16) {
		if address == cfg.ListIP.String() || (address != "" && (address == joins.Host() || address == joins.OutsideHost())) ||
			(cfg.PublicIP.IsValid() && address == cfg.PublicIP.String()) ||
			(out.Info().Host != "" && address == out.Info().Host) ||
			(out.Info().IP.IsValid() && address == out.Info().IP.String()) {
			mgr.NoteMenuPick(int(port), gamertag, xuid, verified)
		}
	}

	// Web panel.
	panel, err := web.New(web.Options{
		Port:         webPort,
		TLS:          envBool("WEB_TLS", true),
		Password:     os.Getenv("PANEL_PASSWORD"),
		DataDir:      cfg.DataDir,
		HostIP:       cfg.ListIP.String(),
		ListName:     cfg.ListName,
		Version:      version,
		Outside:      out,
		Xbox:         xboxAccount,
		ConsoleJoins: joins,
		Offsite:      off,
		Notifier:     notifier,
	}, mgr)
	if err != nil {
		slog.Error("web panel setup failed", "error", err)
		os.Exit(1)
	}

	var wg sync.WaitGroup
	failed := make(chan error, 2)
	wg.Add(5)
	go func() {
		defer wg.Done()
		out.Run(ctx)
	}()
	go xboxAccount.Run(ctx)
	go func() {
		defer wg.Done()
		off.Run(ctx)
	}()
	go func() {
		defer wg.Done()
		notifier.Run(ctx)
	}()
	notifier.Send(notify.Event{Kind: notify.PanelStarted, Title: "Block Party started",
		Text: fmt.Sprintf("The panel (version %s) started, with %d server(s).", version, len(mgr.List()))})
	go func() {
		defer wg.Done()
		if err := panel.Run(ctx); err != nil {
			failed <- fmt.Errorf("web panel: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := serverlist.Run(ctx, cfg); err != nil {
			failed <- fmt.Errorf("server list: %w", err)
		}
	}()

	exitCode := 0
	select {
	case <-ctx.Done():
	case err := <-failed:
		slog.Error("stopping", "error", err)
		exitCode = 1
		stop()
	}
	slog.Info("shutting down; stopping game servers so their worlds are saved")
	mgr.StopAll()
	wg.Wait()
	os.Exit(exitCode)
}

// resetPassword makes a one-time code for setting a new owner password. Run
// it inside the container: docker exec blockparty blockparty reset-password
func resetPassword() int {
	dir := envOr("DATA_DIR", "/data")
	code, err := auth.WriteResetCode(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "couldn't make a reset code:", err)
		return 1
	}
	fmt.Println("Reset code:", code)
	fmt.Println()
	fmt.Println("Open the panel, choose \"Forgot your password?\" and enter this code with a new")
	fmt.Println("password. It works once. Every browser is signed out when it's used.")
	return 0
}

func envInt(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive number, got %q", key, v)
	}
	return n, nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
