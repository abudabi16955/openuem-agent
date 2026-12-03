//go:build windows

package agent

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/go-co-op/gocron/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	openuem_nats "github.com/open-uem/nats"
	"github.com/open-uem/openuem-agent/internal/agent/dsc"
	"github.com/open-uem/openuem-agent/internal/bitlocker"
	"github.com/open-uem/openuem-agent/internal/commands/deploy"
	rd "github.com/open-uem/openuem-agent/internal/commands/remote-desktop"
	"github.com/open-uem/openuem-agent/internal/commands/report"
	"github.com/open-uem/openuem-agent/internal/commands/runtime"
	"github.com/open-uem/openuem-agent/internal/commands/sftp"
	"github.com/open-uem/openuem-agent/internal/selfservice"
	openuem_utils "github.com/open-uem/utils"
	"github.com/open-uem/wingetcfg/wingetcfg"
	"golang.org/x/sys/windows/registry"
	"gopkg.in/yaml.v3"
)

func (a *Agent) Start() {

	log.Println("[INFO]: agent has been started!")

	// Log agent associated user
	currentUser, err := user.Current()
	if err != nil {
		log.Printf("[ERROR]: %v", err)
	}
	log.Printf("[INFO]: agent is run as %s", currentUser.Username)

	a.Config.ExecuteTaskEveryXMinutes = SCHEDULETIME_5MIN
	if err := a.Config.WriteConfig(); err != nil {
		log.Fatalf("[FATAL]: could not write agent config: %v", err)
	}

	// Agent started so reset restart required flag
	if err := a.Config.ResetRestartRequiredFlag(); err != nil {
		log.Fatalf("[FATAL]: could not reset restart required flag, reason: %v", err)
	}

	// Start task scheduler
	a.TaskScheduler.Start()
	log.Println("[INFO]: task scheduler has started!")

	// Start BadgerDB KV and SFTP server only if port is set
	if a.Config.SFTPPort != "" && !a.Config.SFTPDisabled {
		cwd, err := Getwd()
		if err != nil {
			log.Println("[ERROR]: could not get working directory")
			return
		}

		badgerPath := filepath.Join(cwd, "badgerdb")
		if err := os.RemoveAll(badgerPath); err != nil {
			log.Println("[ERROR]: could not remove badgerdb directory")
			return
		}

		if err := os.MkdirAll(badgerPath, 0660); err != nil {
			log.Println("[ERROR]: could not recreate badgerdb directory")
			return
		}

		a.BadgerDB, err = badger.Open(badger.DefaultOptions(filepath.Join(cwd, "badgerdb")))
		if err != nil {
			log.Printf("[ERROR]: %v", err)
		}

		go func() {
			a.SFTPServer = sftp.New()
			err = a.SFTPServer.Serve(":"+a.Config.SFTPPort, a.SFTPCert, a.CACert, a.BadgerDB)
			if err != nil {
				log.Printf("[ERROR]: %v", err)
			}
			log.Println("[INFO]: SFTP server has started!")
		}()
	} else {
		log.Println("[INFO]: SFTP port is not set so SFTP server is not started!")
	}

	// Try to connect to NATS server and start a reconnect job if failed
	a.NATSConnection, err = openuem_nats.ConnectWithNATS(a.Config.NATSServers, a.Config.AgentCert, a.Config.AgentKey, a.Config.CACert, a.Config.WebSocketPort)
	if err != nil {
		log.Printf("[ERROR]: %v", err)
		a.startNATSConnectJob()
		return
	}
	a.SubscribeToNATSSubjects()
	go a.CheckBitLockerEscrow(false)
	a.StartSelfService()

	// Run report for the first time after start if agent is enabled
	if a.Config.Enabled {
		r := a.RunReport()
		if r == nil {
			return
		}

		// Send first report to NATS
		if err := a.SendReport(r); err != nil {
			a.Config.ExecuteTaskEveryXMinutes = SCHEDULETIME_5MIN // Try to send it again in 5 minutes
			log.Printf("[ERROR]: report could not be send to NATS server!, reason: %s\n", err.Error())
		} else {
			// Get remote config
			if err := a.GetRemoteConfig(); err != nil {
				log.Printf("[ERROR]: could not get remote config %v", err)
			}
			log.Println("[INFO]: remote config requested")

			// Start scheduled report job with default frequency
			a.Config.ExecuteTaskEveryXMinutes = a.Config.DefaultFrequency
		}

		if err := a.Config.WriteConfig(); err != nil {
			log.Fatalf("[FATAL]: could not write agent config: %v", err)
		}

		a.startReportJob()
	}

	// Start other jobs associated
	a.startPendingACKJob()
	a.startCheckForWinGetProfilesJob()
}

func (a *Agent) startNATSConnectJob() error {
	var err error

	if a.Config.ExecuteTaskEveryXMinutes == 0 {
		a.Config.ExecuteTaskEveryXMinutes = SCHEDULETIME_5MIN
	}

	// Create task for running the agent
	a.NATSConnectJob, err = a.TaskScheduler.NewJob(
		gocron.DurationJob(
			time.Duration(time.Duration(a.Config.ExecuteTaskEveryXMinutes)*time.Minute),
		),
		gocron.NewTask(
			func() {
				a.NATSConnection, err = openuem_nats.ConnectWithNATS(a.Config.NATSServers, a.Config.AgentCert, a.Config.AgentKey, a.Config.CACert, a.Config.WebSocketPort)
				if err != nil {
					return
				}

				// We have connected
				a.TaskScheduler.RemoveJob(a.NATSConnectJob.ID())
				a.SubscribeToNATSSubjects()
				go a.CheckBitLockerEscrow(false)
				if a.SelfService != nil {
					a.SelfService.UpdateNATSConnection(a.NATSConnection)
				} else {
					a.StartSelfService()
				}

				// Start the rest of tasks
				a.startReportJob()
				a.startPendingACKJob()
				a.startCheckForWinGetProfilesJob()
			},
		),
	)
	if err != nil {
		log.Fatalf("[FATAL]: could not start the NATS connect job: %v", err)
		return err
	}
	log.Printf("[INFO]: new NATS connect job has been scheduled every %d minutes", a.Config.ExecuteTaskEveryXMinutes)
	return nil
}

func (a *Agent) StartRemoteDesktopSubscribe() error {
	_, err := a.NATSConnection.QueueSubscribe("agent.startvnc."+a.Config.UUID, "openuem-agent-management", func(msg *nats.Msg) {

		loggedOnUser, err := report.GetLoggedOnUsername()
		if err != nil {
			log.Println("[ERROR]: could not get logged on username")
			return
		}

		sid, err := report.GetSID(loggedOnUser)
		if err != nil {
			log.Println("[ERROR]: could not get SID for logged on user")
			return
		}

		// Instantiate new remote desktop service, but first try to check if certificates are there
		a.GetServerCertificate()
		if a.ServerCertPath == "" || a.ServerKeyPath == "" {
			log.Println("[ERROR]: Remote Desktop requires a server certificate that it's not ready")
			return
		}

		v, err := rd.New(a.ServerCertPath, a.ServerKeyPath, sid, a.Config.VNCProxyPort)
		if err != nil {
			log.Println("[ERROR]: could not get a Remote Desktop service")
			return
		}

		// Unmarshal data
		var rdConn openuem_nats.VNCConnection
		if err := json.Unmarshal(msg.Data, &rdConn); err != nil {
			log.Println("[ERROR]: could not unmarshall Remote Desktop connection")
			return
		}

		// Start Remote Desktop server
		a.RemoteDesktop = v
		v.Start(rdConn.PIN, rdConn.NotifyUser)

		if err := msg.Respond([]byte("Remote Desktop service started!")); err != nil {
			log.Printf("[ERROR]: could not respond to agent start remote desktop message, reason: %v\n", err)
		}
	})

	if err != nil {
		return fmt.Errorf("[ERROR]: could not subscribe to agent start remote desktop, reason: %v", err)
	}
	return nil
}

func (a *Agent) RebootSubscribe() error {
	_, err := a.NATSConnection.QueueSubscribe("agent.reboot."+a.Config.UUID, "openuem-agent-management", func(msg *nats.Msg) {
		log.Println("[INFO]: reboot request received")
		if err := msg.Respond([]byte("Reboot!")); err != nil {
			log.Printf("[ERROR]: could not respond to agent reboot message, reason: %v\n", err)
		}

		action := openuem_nats.RebootOrRestart{}
		if err := json.Unmarshal(msg.Data, &action); err != nil {
			log.Printf("[ERROR]: could not unmarshal to agent reboot message, reason: %v\n", err)
			return
		}

		when := int(time.Until(action.Date).Seconds())
		if when > 0 {
			if err := exec.Command("cmd", "/C", "shutdown", "/r", "/t", strconv.Itoa(when)).Run(); err != nil {
				fmt.Printf("[ERROR]: could not initiate power off, reason: %v", err)
			}
		} else {
			if err := exec.Command("cmd", "/C", "shutdown", "/r").Run(); err != nil {
				fmt.Printf("[ERROR]: could not initiate power off, reason: %v", err)
			}
		}
	})

	if err != nil {
		return fmt.Errorf("[ERROR]: could not subscribe to agent reboot, reason: %v", err)
	}
	return nil
}

func (a *Agent) PowerOffSubscribe() error {
	_, err := a.NATSConnection.QueueSubscribe("agent.poweroff."+a.Config.UUID, "openuem-agent-management", func(msg *nats.Msg) {
		log.Println("[INFO]: power off request received")
		if err := msg.Respond([]byte("Power Off!")); err != nil {
			log.Printf("[ERROR]: could not respond to agent power off message, reason: %v\n", err)
			return
		}

		action := openuem_nats.RebootOrRestart{}
		if err := json.Unmarshal(msg.Data, &action); err != nil {
			log.Printf("[ERROR]: could not unmarshal to agent power off message, reason: %v\n", err)
			return
		}

		when := int(time.Until(action.Date).Seconds())
		if when > 0 {
			if err := exec.Command("cmd", "/C", "shutdown", "/s", "/t", strconv.Itoa(when)).Run(); err != nil {
				log.Printf("[ERROR]: could not initiate power off, reason: %v", err)
			}
		} else {
			if err := exec.Command("cmd", "/C", "shutdown", "/s").Run(); err != nil {
				log.Printf("[ERROR]: could not initiate shutdown, reason: %v", err)
			}
		}
	})

	if err != nil {
		return fmt.Errorf("[ERROR]: could not subscribe to agent power off, reason: %v", err)
	}
	return nil
}

func (a *Agent) startCheckForWinGetProfilesJob() error {
	var err error
	// Create task for running the agent

	if a.Config.WingetConfigureFrequency == 0 {
		a.Config.WingetConfigureFrequency = SCHEDULETIME_30MIN
	}

	a.WingetConfigureJob, err = a.TaskScheduler.NewJob(
		gocron.DurationJob(
			time.Duration(a.Config.WingetConfigureFrequency)*time.Minute,
		),
		gocron.NewTask(a.GetWingetConfigureProfiles),
	)
	if err != nil {
		log.Fatalf("[FATAL]: could not start the check for WinGet profiles job, reason: %v", err)
		return err
	}
	log.Printf("[INFO]: new check for WinGet profiles job has been scheduled every %d minutes", a.Config.WingetConfigureFrequency)
	return nil
}

func (a *Agent) GetWingetConfigureProfiles() {
	if a.Config.Debug {
		log.Println("[DEBUG]: running task WinGet profiles job")
	}

	profileRequest := openuem_nats.CfgProfiles{
		AgentID:             a.Config.UUID,
		SupportsUploadedMSI: true,
		SupportsUploadedEXE: true,
	}

	if a.Config.Debug {
		log.Println("[DEBUG]: going to send a wingetcfg.profile request")
	}

	data, err := json.Marshal(profileRequest)
	if err != nil {
		log.Printf("[ERROR]: could not marshal profile request, reason: %v", err)
	}

	if a.Config.Debug {
		log.Println("[DEBUG]: wingetcfg.profile sending request")
	}

	msg, err := a.NATSConnection.Request("wingetcfg.profiles", data, 5*time.Minute)
	if err != nil {
		log.Printf("[ERROR]: could not send request to agent worker, reason: %v", err)
		if err := a.Config.SetRestartRequiredFlag(); err != nil {
			log.Printf("[ERROR]: could not set restart required flag, reason: %v\n", err)
			return
		}
	}

	a.ProcessProfileResponse(msg, false)
}

// Scheduled and on-demand profiles share the task control file.
var windowsProfileTasksMu sync.Mutex

func (a *Agent) ProcessProfileResponse(msg *nats.Msg, force bool) {
	windowsProfileTasksMu.Lock()
	defer windowsProfileTasksMu.Unlock()

	profiles := []openuem_nats.ProfileConfig{}

	if a.Config.Debug {
		log.Println("[DEBUG]: wingetcfg.profile request sent")
		if msg.Data != nil {
			log.Println("[DEBUG]: received wingetcfg.profile response")
		}
	}

	if err := yaml.Unmarshal(msg.Data, &profiles); err != nil {
		log.Printf("[ERROR]: could not unmarshal profiles response from agent worker, reason: %v", err)
	}

	if a.Config.Debug {
		log.Println("[DEBUG]: wingetcfg.profile response unmarshalled")
	}

	for _, p := range profiles {
		profileReport := openuem_nats.ProfileReport{
			AgentID:   a.Config.UUID,
			ProfileID: p.ProfileID,
			Success:   true,
		}
		if p.UnsupportedReason != "" {
			profileReport.Success = false
			profileReport.Error = p.UnsupportedReason
			if err := a.SendProfileReport(&profileReport); err != nil {
				log.Printf("[ERROR]: could not report unsupported profile: %v", err)
			}
			continue
		}

		if a.Config.Debug {
			log.Println("[DEBUG]: wingetcfg.profile to be unmarshalled")
		}

		cfg, err := yaml.Marshal(p.WinGetConfig)
		if err != nil {
			log.Printf("[ERROR]: could not marshal YAML file with winget configuration, reason: %v", err)
			continue
		}

		if a.Config.Debug {
			log.Println("[DEBUG]: we're going to apply the configuration")
		}

		// Read task control file
		cwd, err := openuem_utils.GetWd()
		if err != nil {
			log.Printf("[ERROR]: could not get working directory, reason %v", err)
			return
		}
		taskControlPath := filepath.Join(cwd, "powershell", "tasks.json")
		taskControl, err := dsc.ReadTaskControlFile(taskControlPath)

		if err != nil {
			log.Printf("[ERROR]: tasks control file is not available, reason %v", err)
			return
		}

		errData := ""

		taskReports, err := a.ApplyConfiguration(p.ProfileID, cfg, p.Exclusions, p.Deployments, p.UploadedMSI, p.UploadedEXE, taskControl, taskControlPath, force)
		if err != nil {
			log.Println("[ERROR]: could not apply profile")
			profileReport.Error = err.Error()
		}

		profileReport.Tasks = taskReports
		for _, t := range taskReports {
			if t.Timeout {
				profileReport.Timeout = true
				profileReport.Success = false
			}
			if t.Failed {
				profileReport.Success = false
			}
		}

		// Netbird tasks
		if len(p.NetBirdConfig) > 0 {
			tasks, err := a.ApplyNetBirdConfiguration(p, taskControl, taskControlPath)
			if err != nil {
				log.Println("[ERROR]: could not apply Netbird configuration file")

				if errData != "" {
					errData = strings.Join([]string{errData, err.Error()}, ",")
				} else {
					errData = err.Error()
				}
			}
			profileReport.Error = errData

			for _, t := range tasks {
				if t.Failed {
					profileReport.Success = false
					break
				}
			}

			profileReport.Tasks = append(profileReport.Tasks, tasks...)
		}

		// Report if application was successful or not
		if err := a.SendProfileReport(&profileReport); err != nil {
			log.Println("[ERROR]: could not report if profile was applied succesfully or no")
		}
	}

}

func (a *Agent) ApplyConfiguration(profileID int, config []byte, exclusions, deployments []string, uploadedMSI map[string]openuem_nats.UploadedMSIPackage, uploadedEXE map[string]openuem_nats.UploadedEXEPackage, taskControl *dsc.TaskControl, taskControlPath string, force bool) ([]openuem_nats.TaskReport, error) {
	var cfg wingetcfg.WinGetCfg

	// Unmarshall profile
	if err := yaml.Unmarshal(config, &cfg); err != nil {
		return nil, err
	}

	ID := strconv.Itoa(profileID)
	if taskControl.ProfilesRunning == nil {
		taskControl.ProfilesRunning = map[string]time.Time{
			ID: time.Now(),
		}
	} else {
		when, ok := taskControl.ProfilesRunning[ID]
		if !ok {
			taskControl.ProfilesRunning[ID] = time.Now()
		} else {
			// Clear stalled profile for more than 24 hours
			if time.Now().After(when.Add(24 * time.Hour)) {
				log.Printf("[INFO]: found previous task %s that hasn't be re-run for more than 24 hours", ID)
				taskControl.ProfilesRunning[ID] = time.Now()
			} else {
				log.Printf("[INFO]: previous profile %s is marked as running, not relaunching, ", ID)
				return nil, nil
			}
		}
	}
	if err := dsc.SaveTaskControl(taskControlPath, taskControl); err != nil {
		log.Printf("[ERROR]: could not save new profile %s running, reason: %v", ID, err)
		return nil, err
	}

	defer func() {
		delete(taskControl.ProfilesRunning, ID)
		if err := dsc.SaveTaskControl(taskControlPath, taskControl); err != nil {
			log.Printf("[ERROR]: could not remove profile %s from running, reason: %v", ID, err)
			return
		}
	}()

	// Run tasks defined in the profile and report if profile was applied successfully
	reports, err := a.RunTasks(cfg, profileID, uploadedMSI, taskControlPath, taskControl, force)
	if err != nil || len(uploadedEXE) == 0 {
		return reports, err
	}
	exeReports := a.runUploadedEXEProfileTasks(profileID, uploadedEXE, taskControlPath, taskControl, force, a.executeUploadedEXE)
	return append(reports, exeReports...), nil
}

func (a *Agent) CheckIfCfgPackagesInstalled(cfg wingetcfg.WinGetCfg, installed string) {
	for _, r := range cfg.Properties.Resources {
		if r.Resource == wingetcfg.WinGetPackageResource {
			packageID := r.Settings["id"].(string)
			packageName := r.Directives.Description
			if r.Settings["Ensure"].(string) == "Present" {
				if strings.Contains(installed, packageID) {
					if err := a.SendWinGetCfgDeploymentReport(packageID, packageName, "install"); err != nil {
						log.Printf("[ERROR]: could not send WinGetCfg deployment report, reason: %v", err)
						continue
					}
				}
			} else {
				if !strings.Contains(installed, packageID) {
					if err := a.SendWinGetCfgDeploymentReport(packageID, packageName, "uninstall"); err != nil {
						log.Printf("[ERROR]: could not send WinGetCfg deployment report, reason: %v", err)
						continue
					}
				}
			}
		}
	}
}

func (a *Agent) SendWinGetCfgDeploymentReport(packageID, packageName, action string) error {
	// Notify, OpenUEM that a new package has been deployed
	deployment := openuem_nats.DeployAction{
		AgentId:     a.Config.UUID,
		PackageId:   packageID,
		PackageName: packageName,
		When:        time.Now(),
		Action:      action,
	}

	data, err := json.Marshal(deployment)
	if err != nil {
		return err
	}

	if _, err := a.NATSConnection.Request("wingetcfg.deploy", data, 2*time.Minute); err != nil {
		return err
	}

	return nil
}

func (a *Agent) SendWinGetCfgExcludedPackage(packageIDs []string) {
	for _, id := range packageIDs {
		deployment := openuem_nats.DeployAction{
			AgentId:   a.Config.UUID,
			PackageId: id,
		}

		data, err := json.Marshal(deployment)
		if err != nil {
			log.Printf("[ERROR]: could not marshal package exclude for package %s and agent %s", id, a.Config.UUID)
			return
		}

		if _, err := a.NATSConnection.Request("wingetcfg.exclude", data, 2*time.Minute); err != nil {
			log.Printf("[ERROR]: could not send package exclude for package %s and agent %s", id, a.Config.UUID)
		}
	}
}

func (a *Agent) RescheduleWingetConfigureTask() {
	a.TaskScheduler.RemoveJob(a.WingetConfigureJob.ID())
	a.startCheckForWinGetProfilesJob()
}

func (a *Agent) NewConfigSubscribe() error {
	_, err := a.NATSConnection.Subscribe("agent.newconfig", func(msg *nats.Msg) {

		config := openuem_nats.Config{}
		err := json.Unmarshal(msg.Data, &config)
		if err != nil {
			log.Printf("[ERROR]: could not get new config to apply, reason: %v\n", err)
			return
		}

		a.Config.DefaultFrequency = config.AgentFrequency

		if a.Config.SFTPDisabled != config.SFTPDisabled {
			if err := a.Config.SetRestartRequiredFlag(); err != nil {
				log.Printf("[ERROR]: could not set restart required flag, reason: %v\n", err)
				return
			}
		}
		a.Config.SFTPDisabled = config.SFTPDisabled

		a.Config.RemoteAssistanceDisabled = config.RemoteAssistanceDisabled

		// Should we re-schedule agent report?
		if a.Config.ExecuteTaskEveryXMinutes != SCHEDULETIME_5MIN {
			a.Config.ExecuteTaskEveryXMinutes = a.Config.DefaultFrequency
			a.RescheduleReportRunTask()
		}

		// Should we re-schedule winget configure task?
		if config.WinGetFrequency != 0 {
			a.Config.WingetConfigureFrequency = config.WinGetFrequency
			a.RescheduleWingetConfigureTask()
		}

		if err := a.Config.WriteConfig(); err != nil {
			log.Fatalf("[FATAL]: could not write agent config: %v", err)
		}
		log.Println("[INFO]: new config has been set from console")
	})

	if err != nil {
		return fmt.Errorf("[ERROR]: could not subscribe to agent uninstall package, reason: %v", err)
	}
	return nil
}

func (a *Agent) AgentCertificateHandler(msg jetstream.Msg) {

	data := openuem_nats.AgentCertificateData{}

	if err := json.Unmarshal(msg.Data(), &data); err != nil {
		log.Printf("[ERROR]: could not unmarshal agent certificate data, reason: %v\n", err)
		if err := msg.Ack(); err != nil {
			log.Printf("[ERROR]: could not ACK message, reason: %v", err)
		}
		return
	}

	wd, err := openuem_utils.GetWd()
	if err != nil {
		log.Printf("[ERROR]: could not get working directory, reason: %v\n", err)
		if err := msg.Ack(); err != nil {
			log.Printf("[ERROR]: could not ACK message, reason: %v", err)
		}
		return
	}

	if err := os.MkdirAll(filepath.Join(wd, "certificates"), 0660); err != nil {
		log.Printf("[ERROR]: could not create certificates folder, reason: %v\n", err)
		if err := msg.Ack(); err != nil {
			log.Printf("[ERROR]: could not ACK message, reason: %v", err)
		}
		return
	}

	keyPath := filepath.Join(wd, "certificates", "server.key")

	privateKey, err := x509.ParsePKCS1PrivateKey(data.PrivateKeyBytes)
	if err != nil {
		log.Printf("[ERROR]: could not get private key, reason: %v\n", err)
		if err := msg.Ack(); err != nil {
			log.Printf("[ERROR]: could not ACK message, reason: %v", err)
		}
		return
	}

	err = openuem_utils.SavePrivateKey(privateKey, keyPath)
	if err != nil {
		log.Printf("[ERROR]: could not save agent private key, reason: %v\n", err)
		if err := msg.Ack(); err != nil {
			log.Printf("[ERROR]: could not ACK message, reason: %v", err)
		}
		return
	}
	log.Printf("[INFO]: Agent private key saved in %s", keyPath)

	certPath := filepath.Join(wd, "certificates", "server.cer")
	err = openuem_utils.SaveCertificate(data.CertBytes, certPath)
	if err != nil {
		log.Printf("[ERROR]: could not save agent certificate, reason: %v\n", err)
		if err := msg.Ack(); err != nil {
			log.Printf("[ERROR]: could not ACK message, reason: %v", err)
		}
		return
	}
	log.Printf("[INFO]: Agent certificate saved in %s", keyPath)

	// The self-service package client may have started before this certificate
	// was provisioned; rebuild its mTLS client and refresh the catalog.
	if a.SelfService != nil {
		if err := a.SelfService.ReloadPackageHTTPClient(); err != nil {
			log.Printf("[WARN]: could not reload self-service package client after certificate provisioning: %v", err)
		} else {
			go func() { _ = a.SelfService.SyncCatalog() }()
		}
	}

	if err := msg.Ack(); err != nil {
		log.Printf("[ERROR]: could not ACK message, reason: %v", err)
	}

	// Finally run a new report to inform that the certificate is ready
	r := a.RunReport()
	if r == nil {
		return
	}
}

func (a *Agent) GetServerCertificate() {

	cwd, err := openuem_utils.GetWd()
	if err != nil {
		log.Println("[ERROR]: could not get current working directory")
	}
	serverCertPath := filepath.Join(cwd, "certificates", "server.cer")
	_, err = openuem_utils.ReadPEMCertificate(serverCertPath)
	if err != nil {
		log.Printf("[ERROR]: could not read server certificate")
	} else {
		a.ServerCertPath = serverCertPath
	}

	serverKeyPath := filepath.Join(cwd, "certificates", "server.key")
	_, err = openuem_utils.ReadPEMPrivateKey(serverKeyPath)
	if err != nil {
		log.Printf("[ERROR]: could not read server private key")
	} else {
		a.ServerKeyPath = serverKeyPath
	}
}

func (a *Agent) ExecutePowerShellScript(script string, timeout ...time.Duration) (string, string, bool, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	t := 300 * time.Second
	if len(timeout) > 0 && timeout[0] > 0 {
		t = timeout[0]
	}

	if script != "" {
		file, err := os.CreateTemp(os.TempDir(), "*.ps1")
		if err != nil {
			log.Printf("[ERROR]: could not create temp ps1 file, reason: %v", err)
			return "", "", false, fmt.Errorf("could not create temp ps1 file, reason: %v", err)
		}
		defer func() {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}()

		scriptBytes := preparePowerShellScript(script)
		if _, err := file.Write(scriptBytes); err != nil {
			log.Printf("[ERROR]: could not execute write on temp ps1 file, reason: %v", err)
			return "", "", false, fmt.Errorf("could not execute write on temp ps1 file, reason: %v", err)
		}
		if err := file.Close(); err != nil {
			log.Printf("[ERROR]: could not close temp ps1 file, reason: %v", err)
			return "", "", false, fmt.Errorf("could not close temp ps1 file, reason: %v", err)
		}

		// Get current Execution-Policy
		out, err := exec.Command("PowerShell", "-NoProfile", "-NonInteractive", "-command", "Get-ExecutionPolicy -Scope CurrentUser").CombinedOutput()
		if err != nil {
			log.Printf("[WARN]: could not get current Powershell execution policy, reason: %v, %s", err, string(out))
		} else {
			currentExecutionPolicy := strings.TrimSpace(string(out))

			// Set ExecutionPolicy temporarily to RemoteSigned
			out, err = exec.Command("PowerShell", "-NoProfile", "-NonInteractive", "-command", "Set-ExecutionPolicy RemoteSigned -Scope CurrentUser").CombinedOutput()
			if err != nil {
				log.Printf("[WARN]: could not set Powershell execution policy to RemoteSigned temporarily, reason: %v, %s", err, string(out))
			} else {
				defer func() {
					// Revert back to previous ExecutionPolicy
					out, err = exec.Command("PowerShell", "-NoProfile", "-NonInteractive", "-command", fmt.Sprintf("Set-ExecutionPolicy %s -Scope CurrentUser", currentExecutionPolicy)).CombinedOutput()
					if err != nil {
						log.Printf("[WARN]: could not revert the Powershell execution policy to RemoteSigned temporarily, reason: %v, %s", err, string(out))
					}
				}()
			}
		}

		// Execute script with NoProfile, NonInteractive, ExecutionPolicy Bypass, and UTF-8 encoding
		cmd := exec.Command("PowerShell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", file.Name())
		cmd.Stderr = &stderr
		cmd.Stdout = &stdout
		if err := cmd.Start(); err != nil {
			log.Printf("[ERROR]: could not start powershell script, reason: %v", err)
			return "", "", false, fmt.Errorf("could not start powershell script, reason: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()

		var timer <-chan time.Time
		if t > 0 {
			tmr := time.NewTimer(t)
			defer tmr.Stop()
			timer = tmr.C
		}

		select {
		case <-timer:
			log.Printf("[WARN]: powershell script timed out after %v, killing process tree for PID %d", t, cmd.Process.Pid)
			if killErr := dsc.KillProcessTreeWindows(cmd.Process.Pid); killErr != nil {
				_ = cmd.Process.Kill()
			}
			<-done
			return stdout.String(), fmt.Sprintf("powershell script execution timed out after %v", t), true, dsc.ErrTimeout
		case err := <-done:
			if err != nil {
				log.Printf("[ERROR]: could not execute powershell script, reason: %v, %s", err, stderr.String())
				return stdout.String(), stderr.String(), false, fmt.Errorf("could not execute powershell script, reason: %v", err)
			}
		}

		if a.Config.Debug {
			log.Printf("[DEBUG]: a script should have run: PowerShell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File %s", file.Name())
		}

		return stdout.String(), stderr.String(), false, nil
	}

	return "", "", false, nil
}

func (a *Agent) RunTasks(cfg wingetcfg.WinGetCfg, profileID int, uploadedMSI map[string]openuem_nats.UploadedMSIPackage, taskControlPath string, taskControl *dsc.TaskControl, force bool) ([]openuem_nats.TaskReport, error) {
	taskReports := []openuem_nats.TaskReport{}

	for _, resource := range cfg.Properties.Resources {
		startTime := time.Now().Local().Format(time.RFC3339Nano)
		taskID := getTaskIDFromResource(resource)
		name := getTaskNameFromResource(resource, taskID)
		startReport := openuem_nats.TaskStartReport{
			ProfileID: profileID,
			AgentID:   a.Config.UUID,
			TaskID:    taskID,
			Name:      name,
			StartTime: startTime,
		}
		if err := a.SendTaskStartReport(&startReport); err != nil {
			log.Printf("[ERROR]: could not send task start report for %s: %v", name, err)
		}

		var taskReport *openuem_nats.TaskReport
		var err error

		switch resource.Resource {
		case wingetcfg.OpenUEMPowershell:
			taskReport, err = a.PowershellTask(resource, taskControlPath, taskControl, force)
		case wingetcfg.WinGetLocalGroupResource:
			taskReport, err = a.LocalGroupTask(resource, taskControlPath, taskControl, force)
		case wingetcfg.WinGetLocalUserResource:
			taskReport, err = a.LocalUserTask(resource, taskControlPath, taskControl, force)
		case wingetcfg.WinGetMSIPackageResource:
			if descriptor, ok := uploadedMSI[resource.ID]; ok {
				uploadedMSILock.Lock()
				a.GetServerCertificate()
				client, clientErr := uploadedMSIHTTPClient(a.ServerCertPath, a.ServerKeyPath, a.Config.CACert)
				if clientErr == nil {
					cacheDir := filepath.Join(filepath.Dir(taskControlPath), "uploaded-msi")
					var localPath string
					localPath, clientErr = downloadUploadedMSI(context.Background(), client, a.Config.ConsoleURL, cacheDir, descriptor)
					if clientErr == nil {
						clientErr = secureUploadedMSI(localPath)
					}
					if clientErr == nil {
						settings := make(map[string]any, len(resource.Settings))
						for key, value := range resource.Settings {
							settings[key] = value
						}
						settings["Path"] = localPath
						resource.Settings = settings
					}
				}
				uploadedMSILock.Unlock()
				if clientErr != nil {
					err = clientErr
					break
				}
			}
			taskReport, err = a.MSIPackageTask(resource, taskControlPath, taskControl, force)
		case wingetcfg.WinGetPackageResource:
			taskReport, err = a.PackageManagementTask(resource, taskControlPath, taskControl, force)
		case wingetcfg.WinGetRegistryResource:
			taskReport, err = a.RegistryTask(resource, taskControlPath, taskControl, force)
		}

		if err != nil {
			log.Printf("[ERROR]: task %s execution failed: %v", name, err)
			if taskReport == nil {
				taskReport = &openuem_nats.TaskReport{
					Name:      name,
					StdErr:    err.Error(),
					Failed:    true,
					Timeout:   errors.Is(err, dsc.ErrTimeout),
					StartTime: startTime,
					EndTime:   time.Now().Local().Format(time.RFC3339Nano),
				}
			} else {
				taskReport.Failed = true
				if taskReport.StdErr == "" {
					taskReport.StdErr = err.Error()
				}
				if errors.Is(err, dsc.ErrTimeout) {
					taskReport.Timeout = true
				}
			}
		}

		if taskReport != nil {
			if taskReport.StartTime == "" {
				taskReport.StartTime = startTime
			}
			if taskReport.EndTime == "" {
				taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
			}
			taskReports = append(taskReports, *taskReport)
		}
	}

	return taskReports, nil
}

func (a *Agent) PackageManagementTask(r *wingetcfg.WinGetResource, taskControlPath string, t *dsc.TaskControl, force bool) (*openuem_nats.TaskReport, error) {
	packageName := r.Directives.Description

	ensure, err := getEnsureKey(r)
	if err != nil {
		return nil, err
	}

	key, ok := r.Settings["id"]
	if !ok {
		return nil, errors.New("could not find the id key for a package management task")
	}
	packageID := key.(string)

	version := ""
	key, ok = r.Settings["version"]
	if ok {
		version = key.(string)
	}

	keepUpdated := false
	key, ok = r.Settings["uselatest"]
	if ok {
		keepUpdated = key.(bool)
	}

	action := openuem_nats.DeployAction{
		PackageId:      packageID,
		PackageVersion: version,
	}

	if ensure == "Present" {
		taskAlreadySuccessful := slices.Contains(t.Success, r.ID)

		// if a package has to be kept udpdated but hasn't passed 24 hours since the last execution skip
		if keepUpdated {
			timeExecuted, ok := t.Executed[r.ID]
			if ok {
				hasPassed24h := time.Now().After(timeExecuted.Add(24 * time.Hour))
				if !hasPassed24h {
					return nil, nil
				}
			}
		}

		if !taskAlreadySuccessful || force {
			stdout, stderr, err := deploy.InstallPackage(action, keepUpdated, a.Config.Debug)
			if err != nil {
				combinedErr := stderr
				if combinedErr != "" {
					if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
						combinedErr = combinedErr + "\n" + err.Error()
					}
				} else {
					combinedErr = err.Error()
				}
				return &openuem_nats.TaskReport{
					Name:    r.ID,
					StdOut:  stdout,
					StdErr:  combinedErr,
					Failed:  true,
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}, nil
			}

			if err := a.SendWinGetCfgDeploymentReport(packageID, packageName, "install"); err != nil {
				log.Printf("[ERROR]: could not send WinGetCfg deployment report, reason: %v", err)
			}

			// if package must not be kept updated, mark the task as successful
			if !keepUpdated && stderr == "" {
				if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
					log.Printf("[INFO]: could not set task to install %s as successful in JSON control file", packageName)
				}
			}

			taskReport := openuem_nats.TaskReport{
				Name:    r.ID,
				StdOut:  stdout,
				StdErr:  stderr,
				Failed:  stderr != "",
				EndTime: time.Now().Local().Format(time.RFC3339Nano),
			}

			return &taskReport, nil
		}
	} else {
		taskAlreadySuccessful := slices.Contains(t.Success, r.ID)

		if !taskAlreadySuccessful || force {
			stdout, stderr, err := deploy.UninstallPackage(action)
			if err != nil {
				combinedErr := stderr
				if combinedErr != "" {
					if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
						combinedErr = combinedErr + "\n" + err.Error()
					}
				} else {
					combinedErr = err.Error()
				}
				return &openuem_nats.TaskReport{
					Name:    r.ID,
					StdOut:  stdout,
					StdErr:  combinedErr,
					Failed:  true,
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}, nil
			}
			if err := a.SendWinGetCfgDeploymentReport(packageID, packageName, "uninstall"); err != nil {
				log.Printf("[ERROR]: could not send WinGetCfg deployment report, reason: %v", err)
			}

			if stderr == "" {
				if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
					log.Printf("[INFO]: could not set task to uninstall %s as successful in JSON control file", packageName)
				}
			}

			taskReport := openuem_nats.TaskReport{
				Name:    r.ID,
				StdOut:  stdout,
				StdErr:  stderr,
				Failed:  stderr != "",
				EndTime: time.Now().Local().Format(time.RFC3339Nano),
			}

			return &taskReport, nil
		}
	}

	return nil, nil
}

func (a *Agent) RegistryTask(r *wingetcfg.WinGetResource, taskControlPath string, t *dsc.TaskControl, force bool) (*openuem_nats.TaskReport, error) {
	taskReport := openuem_nats.TaskReport{}

	ensure, err := getEnsureKey(r)
	if err != nil {
		return nil, err
	}

	key, err := getStringKey(r, "Key", -1, true)
	if err != nil {
		return nil, err
	}

	forceRegistry, err := getBoolKey(r, "Force", false)
	if err != nil {
		return nil, err
	}

	valueName, err := getStringKey(r, "ValueName", -1, false)
	if err != nil {
		return nil, err
	}

	valueData, err := getStringKey(r, "ValueData", -1, false)
	if err != nil {
		return nil, err
	}

	propertyType, err := getStringKey(r, "ValueType", -1, false)
	if err != nil {
		return nil, err
	}

	hex, err := getBoolKey(r, "Hex", false)
	if err != nil {
		return nil, err
	}

	taskAlreadySuccessful := slices.Contains(t.Success, r.ID)
	if !taskAlreadySuccessful || force {
		if ensure == "Present" {
			if valueName == "" {
				if valueData != "" {
					stdout, stderr, err := dsc.UpdateRegistryKeyDefaultValue(key, valueData)
					if err != nil {
						log.Printf("[ERROR]: could not update registry %s default value, reason: %v", key, err)
						combinedErr := stderr
						if combinedErr != "" {
							if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
								combinedErr = combinedErr + "\n" + err.Error()
							}
						} else {
							combinedErr = err.Error()
						}
						taskReport.Name = r.ID
						taskReport.StdOut = stdout
						taskReport.StdErr = combinedErr
						taskReport.Failed = true
						taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
						return &taskReport, nil
					}
					log.Printf("[INFO]: registry key default value %s has been updated", key)

					taskReport.Name = r.ID
					taskReport.StdOut = stdout
					taskReport.StdErr = stderr
					taskReport.Failed = stderr != ""
					taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)

					if stderr == "" {
						if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
							log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
						}
					}
				} else {
					stdout, stderr, err := dsc.AddRegistryKey(key, forceRegistry)
					if err != nil {
						log.Printf("[ERROR]: could not add registry key %s, reason: %v", key, err)
						combinedErr := stderr
						if combinedErr != "" {
							if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
								combinedErr = combinedErr + "\n" + err.Error()
							}
						} else {
							combinedErr = err.Error()
						}
						taskReport.Name = r.ID
						taskReport.StdOut = stdout
						taskReport.StdErr = combinedErr
						taskReport.Failed = true
						taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
						return &taskReport, nil
					}
					log.Printf("[INFO]: registry key %s has been added", key)

					taskReport.Name = r.ID
					taskReport.StdOut = stdout
					taskReport.StdErr = stderr
					taskReport.Failed = stderr != ""
					taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)

					if stderr == "" {
						if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
							log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
						}
					}
				}

			} else {
				if !wingetcfg.IsValidRegistryValueType(propertyType) {
					return nil, fmt.Errorf("could not add registry value key %s, reason: property type %s is not valid", valueName, propertyType)
				}

				stdout, stderr, err := dsc.AddOrEditRegistryValue(key, valueName, propertyType, valueData, hex, force)
				if err != nil {
					log.Printf("[ERROR]: could not add registry value key %s, reason: %v", valueName, err)
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					taskReport.Name = r.ID
					taskReport.StdOut = stdout
					taskReport.StdErr = combinedErr
					taskReport.Failed = true
					taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
					return &taskReport, nil
				}

				taskReport.Name = r.ID
				taskReport.StdOut = stdout
				taskReport.StdErr = stderr
				taskReport.Failed = stderr != ""
				taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)

				if stderr == "" {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}

				log.Printf("[INFO]: registry key value %s has been added", valueName)
			}

		} else {
			force, err := getBoolKey(r, "Force", false)
			if err != nil {
				return nil, err
			}

			valueName, err := getStringKey(r, "ValueName", -1, false)
			if err != nil {
				return nil, err
			}

			if valueName == "" {
				stdout, stderr, err := dsc.RemoveRegistryKey(key, force)
				if err != nil {
					log.Printf("[ERROR]: could not remove registry key %s, reason: %v", key, err)
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					taskReport.Name = r.ID
					taskReport.StdOut = stdout
					taskReport.StdErr = combinedErr
					taskReport.Failed = true
					taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
					return &taskReport, nil
				}
				log.Printf("[INFO]: registry key %s has been removed", key)

				taskReport.Name = r.ID
				taskReport.StdOut = stdout
				taskReport.StdErr = stderr
				taskReport.Failed = stderr != ""
				taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)

				if stderr == "" {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}
			} else {
				stdout, stderr, err := dsc.RemoveRegistryKeyValue(key, valueName)
				if err != nil {
					log.Printf("[ERROR]: could not remove registry key value %s, reason: %v", valueName, err)
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					taskReport.Name = r.ID
					taskReport.StdOut = stdout
					taskReport.StdErr = combinedErr
					taskReport.Failed = true
					taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
					return &taskReport, nil
				}
				log.Printf("[INFO]: registry key value %s has been removed", valueName)

				taskReport.Name = r.ID
				taskReport.StdOut = stdout
				taskReport.StdErr = stderr
				taskReport.Failed = stderr != ""
				taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)

				if stderr == "" {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}
			}
		}

		return &taskReport, nil
	}

	return nil, nil
}

func (a *Agent) LocalUserTask(r *wingetcfg.WinGetResource, taskControlPath string, t *dsc.TaskControl, force bool) (*openuem_nats.TaskReport, error) {
	taskReport := openuem_nats.TaskReport{}

	ensure, err := getEnsureKey(r)
	if err != nil {
		return nil, err
	}

	username, err := getStringKey(r, "UserName", 20, true)
	if err != nil {
		return nil, err
	}

	taskAlreadySuccessful := slices.Contains(t.Success, r.ID)

	if !taskAlreadySuccessful || force {

		// Create user
		if ensure == "Present" {

			// Set password if exist
			password, err := getStringKey(r, "Password", -1, false)
			if err != nil {
				return nil, err
			}

			// Options - Comment
			comment, err := getStringKey(r, "Description", 48, false)
			if err != nil {
				return nil, err
			}

			// Options - FullName
			fullName, err := getStringKey(r, "FullName", 48, false)
			if err != nil {
				return nil, err
			}

			// Options - Disabled
			disabled, err := getBoolKey(r, "Disabled", false)
			if err != nil {
				return nil, err
			}

			// Options - Password Change Not Allowed
			passwordChangeNotAllowed, err := getBoolKey(r, "PasswordChangeNotAllowed", false)
			if err != nil {
				return nil, err
			}

			// Options - Password never expires
			passwordNeverExpires, err := getBoolKey(r, "PasswordNeverExpires", false)
			if err != nil {
				return nil, err
			}

			// Options - Force password change at logon
			changePasswordAtLogon, err := getBoolKey(r, "PasswordChangeRequired", false)
			if err != nil {
				return nil, err
			}

			stdout, stderr, err := dsc.CreateLocalUser(username, password, comment, fullName, disabled, passwordChangeNotAllowed, passwordNeverExpires, changePasswordAtLogon)
			if err != nil {
				log.Printf("[ERROR]: could not create the local user, reason: %v", err)
				combinedErr := stderr
				if combinedErr != "" {
					if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
						combinedErr = combinedErr + "\n" + err.Error()
					}
				} else {
					combinedErr = err.Error()
				}
				taskReport.Name = r.ID
				taskReport.StdOut = stdout
				taskReport.StdErr = combinedErr
				taskReport.Failed = true
				taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
				return &taskReport, nil
			}

			taskReport.Name = r.ID
			taskReport.StdOut = stdout
			taskReport.StdErr = stderr
			taskReport.Failed = stderr != ""
			taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)

			log.Printf("[INFO]: the local user %s has been added", username)

			if stderr == "" {
				if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
					log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
				}
			}

		} else {
			stdout, stderr, err := dsc.DeleteLocalUser(username)
			if err != nil {
				log.Printf("[ERROR]: could not remove the local user, reason: %v", err)
				combinedErr := stderr
				if combinedErr != "" {
					if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
						combinedErr = combinedErr + "\n" + err.Error()
					}
				} else {
					combinedErr = err.Error()
				}
				taskReport.Name = r.ID
				taskReport.StdOut = stdout
				taskReport.StdErr = combinedErr
				taskReport.Failed = true
				taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)
				return &taskReport, nil
			}

			taskReport.Name = r.ID
			taskReport.StdOut = stdout
			taskReport.StdErr = stderr
			taskReport.Failed = stderr != ""
			taskReport.EndTime = time.Now().Local().Format(time.RFC3339Nano)

			log.Printf("[INFO]: the local user %s has been deleted", username)

			if stderr == "" {
				if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
					log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
				}
			}
		}

		return &taskReport, nil
	}

	return nil, nil
}

func (a *Agent) LocalGroupTask(r *wingetcfg.WinGetResource, taskControlPath string, t *dsc.TaskControl, force bool) (*openuem_nats.TaskReport, error) {

	ensure, err := getEnsureKey(r)
	if err != nil {
		return nil, err
	}

	groupName, err := getStringKey(r, "GroupName", 64, true)
	if err != nil {
		return nil, err
	}

	description, err := getStringKey(r, "Description", 256, false)
	if err != nil {
		return nil, err
	}

	taskAlreadySuccessful := slices.Contains(t.Success, r.ID)

	if !taskAlreadySuccessful || force {

		if ensure == "Present" {
			members, err := getCommaSeparatedStringKey(r, "Members", false)
			if err != nil {
				return nil, err
			}

			membersToInclude, err := getCommaSeparatedStringKey(r, "MembersToInclude", false)
			if err != nil {
				return nil, err
			}

			membersToExclude, err := getCommaSeparatedStringKey(r, "MembersToExclude", false)
			if err != nil {
				return nil, err
			}

			if members == "" && membersToInclude == "" && membersToExclude == "" {
				stdout, stderr, err := dsc.CreateLocalGroup(groupName, description)

				if err != nil {
					log.Printf("[ERROR]: could not create local group, reason: %v", err)
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					taskReport := openuem_nats.TaskReport{
						Name:    r.ID,
						StdOut:  stdout,
						StdErr:  combinedErr,
						Failed:  true,
						EndTime: time.Now().Local().Format(time.RFC3339Nano),
					}
					return &taskReport, nil
				}

				taskReport := openuem_nats.TaskReport{
					Name:    r.ID,
					StdOut:  stdout,
					StdErr:  stderr,
					Failed:  stderr != "",
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}

				log.Printf("[INFO]: the local group %s has been added", groupName)

				if stderr == "" {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}

				return &taskReport, nil
			}

			if members != "" {
				if !dsc.ExistsGroup(groupName) {
					stdout, stderr, err := dsc.CreateLocalGroup(groupName, description)
					if err != nil {
						log.Printf("[ERROR]: could not create local group, reason: %v", err)
						combinedErr := stderr
						if combinedErr != "" {
							if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
								combinedErr = combinedErr + "\n" + err.Error()
							}
						} else {
							combinedErr = err.Error()
						}
						taskReport := openuem_nats.TaskReport{
							Name:    r.ID,
							StdOut:  stdout,
							StdErr:  combinedErr,
							Failed:  true,
							EndTime: time.Now().Local().Format(time.RFC3339Nano),
						}
						return &taskReport, nil
					}

					taskReport := openuem_nats.TaskReport{
						Name:    r.ID,
						StdOut:  stdout,
						StdErr:  stderr,
						Failed:  stderr != "",
						EndTime: time.Now().Local().Format(time.RFC3339Nano),
					}

					if stderr != "" {
						return &taskReport, nil
					}
					log.Printf("[INFO]: the local group %s has been added", groupName)
				}

				stdout, stderr, err := dsc.AddMembersToLocalGroup(groupName, members)
				if err != nil {
					log.Printf("[ERROR]: could not add members to local group, reason: %v", err)
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					taskReport := openuem_nats.TaskReport{
						Name:    r.ID,
						StdOut:  stdout,
						StdErr:  combinedErr,
						Failed:  true,
						EndTime: time.Now().Local().Format(time.RFC3339Nano),
					}
					return &taskReport, nil
				}
				log.Printf("[INFO]: members have been added to local group %s", groupName)

				taskReport := openuem_nats.TaskReport{
					Name:    r.ID,
					StdOut:  stdout,
					StdErr:  stderr,
					Failed:  stderr != "",
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}

				if stderr == "" {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}

				return &taskReport, nil
			}

			if membersToInclude != "" {

				stdout, stderr, err := dsc.AddMembersToLocalGroup(groupName, membersToInclude)
				if err != nil {
					log.Println("stad", stdout, stderr)
					log.Printf("[ERROR]: could not add members to local group, reason: %v", err)
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					taskReport := openuem_nats.TaskReport{
						Name:    r.ID,
						StdOut:  stdout,
						StdErr:  combinedErr,
						Failed:  true,
						EndTime: time.Now().Local().Format(time.RFC3339Nano),
					}
					return &taskReport, nil
				}

				taskReport := openuem_nats.TaskReport{
					Name:    r.ID,
					StdOut:  stdout,
					StdErr:  stderr,
					Failed:  stderr != "",
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}

				if stderr != "" {
					return &taskReport, nil
				}

				log.Printf("[INFO]: members have been added to local group %s", groupName)

				if stderr == "" {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}

				return &taskReport, nil
			}

			if membersToExclude != "" {

				stdout, stderr, err := dsc.RemoveMembersFromLocalGroup(groupName, membersToExclude)
				if err != nil {
					log.Printf("[ERROR]: could not exclude members from local group, reason: %v", err)
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					taskReport := openuem_nats.TaskReport{
						Name:    r.ID,
						StdOut:  stdout,
						StdErr:  combinedErr,
						Failed:  true,
						EndTime: time.Now().Local().Format(time.RFC3339Nano),
					}
					return &taskReport, nil
				}
				log.Printf("[INFO]: members have been removed from local group %s", groupName)

				taskReport := openuem_nats.TaskReport{
					Name:    r.ID,
					StdOut:  stdout,
					StdErr:  stderr,
					Failed:  stderr != "",
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}

				if stderr != "" {
					return &taskReport, nil
				}

				if stderr == "" {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}

				return &taskReport, nil
			}

		} else {
			stdout, stderr, err := dsc.RemoveLocalGroup(groupName)
			if err != nil {
				log.Printf("[ERROR]: could not delete local group, reason: %v", err)
				combinedErr := stderr
				if combinedErr != "" {
					if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
						combinedErr = combinedErr + "\n" + err.Error()
					}
				} else {
					combinedErr = err.Error()
				}
				taskReport := openuem_nats.TaskReport{
					Name:    r.ID,
					StdOut:  stdout,
					StdErr:  combinedErr,
					Failed:  true,
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}
				return &taskReport, nil
			}

			taskReport := openuem_nats.TaskReport{
				Name:    r.ID,
				StdOut:  stdout,
				StdErr:  stderr,
				Failed:  stderr != "",
				EndTime: time.Now().Local().Format(time.RFC3339Nano),
			}

			log.Printf("[INFO]: the local group %s has been deleted", groupName)

			if stderr == "" {
				if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
					log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
				}
			}

			return &taskReport, nil
		}
	}

	return nil, nil
}

func (a *Agent) MSIPackageTask(r *wingetcfg.WinGetResource, taskControlPath string, t *dsc.TaskControl, force bool) (*openuem_nats.TaskReport, error) {

	ensure, err := getEnsureKey(r)
	if err != nil {
		return nil, err
	}

	path, err := getStringKey(r, "Path", -1, true)
	if err != nil {
		return nil, err
	}

	arguments, err := getStringKey(r, "Arguments", -1, false)
	if err != nil {
		return nil, err
	}

	logPath, err := getStringKey(r, "LogPath", -1, false)
	if err != nil {
		return nil, err
	}

	timeoutDuration := getTimeoutFromSettings(r.Settings)
	var timeoutArgs []time.Duration
	if timeoutDuration > 0 {
		timeoutArgs = append(timeoutArgs, timeoutDuration)
	}

	productID, _ := getStringKey(r, "ProductId", -1, false)
	if productID == "" {
		productID, _ = getStringKey(r, "ProductCode", -1, false)
	}
	expectedVersion, _ := getStringKey(r, "Version", -1, false)
	if expectedVersion == "" {
		expectedVersion, _ = getStringKey(r, "PackageVersion", -1, false)
	}

	// If ProductCode or Version is not provided in resource settings, inspect the local MSI package file.
	if (productID == "" || expectedVersion == "") && path != "" {
		if pkgCode, pkgVer, _, err := dsc.GetMSIPackageInfoFunc(path); err == nil {
			if productID == "" && pkgCode != "" {
				productID = pkgCode
			}
			if expectedVersion == "" && pkgVer != "" {
				expectedVersion = pkgVer
			}
		} else {
			log.Printf("[DEBUG]: could not extract MSI properties from %s: %v", path, err)
		}
	}

	if productID == "" && strings.HasPrefix(strings.TrimSpace(path), "{") && strings.HasSuffix(strings.TrimSpace(path), "}") {
		productID = strings.TrimSpace(path)
	}

	if productID == "" && r.Directives.Description != "" {
		for _, part := range strings.Fields(r.Directives.Description) {
			trimmed := strings.TrimSpace(part)
			if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") && len(trimmed) == 38 {
				productID = trimmed
				break
			}
		}
	}

	taskAlreadySuccessful := slices.Contains(t.Success, r.ID)

	// Determine if installation / uninstallation action should execute based on Windows Installer state
	shouldExecute := !taskAlreadySuccessful || force
	if productID != "" {
		isInstalled, installedVersion, queryErr := dsc.IsMSIProductInstalledFunc(productID)
		if queryErr != nil {
			log.Printf("[WARN]: could not query Windows Installer state for product %s: %v", productID, queryErr)
		} else {
			if ensure == "Present" {
				if isInstalled {
					// Compliant if installed and versions match (or no specific version expected)
					isCompliant := expectedVersion == "" || (installedVersion != "" && dsc.VersionsMatch(installedVersion, expectedVersion))
					if isCompliant && !force {
						log.Printf("[INFO]: MSI package %s (ProductCode: %s, Version: %s) is already installed; skipping installation", r.ID, productID, installedVersion)
						if !taskAlreadySuccessful {
							if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
								log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
							}
						}
						return nil, nil
					}
					// Version mismatch (upgrade required) or force requested:
					log.Printf("[INFO]: MSI package %s is installed (version %s), but expected version is %s (force=%v); proceeding with installation", r.ID, installedVersion, expectedVersion, force)
					if taskAlreadySuccessful {
						_ = dsc.RemoveTaskFromSuccess(r.ID, taskControlPath, t)
					}
					shouldExecute = true
				} else {
					// Not installed in Windows Installer (or removed by user outside OpenUEM): restore product!
					log.Printf("[INFO]: MSI package %s (ProductCode: %s) is not installed in Windows Installer; restoring package", r.ID, productID)
					if taskAlreadySuccessful {
						_ = dsc.RemoveTaskFromSuccess(r.ID, taskControlPath, t)
					}
					shouldExecute = true
				}
			} else { // ensure == "Absent"
				if !isInstalled && !force {
					log.Printf("[INFO]: MSI package %s (ProductCode: %s) is already absent from Windows Installer; skipping uninstallation", r.ID, productID)
					if !taskAlreadySuccessful {
						if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
							log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
						}
					}
					return nil, nil
				}
				shouldExecute = true
			}
		}
	}

	if !shouldExecute {
		return nil, nil
	}

	// Acquire the Windows Installer own Global\_MSIExecute mutex so this profile-driven
	// MSI install/uninstall is serialized with any concurrent Self-Service MSI install,
	// avoiding ERROR_INSTALL_ALREADY_RUNNING (1618).
	msiMutexTimeout := 10 * time.Minute
	if timeoutDuration > 0 {
		msiMutexTimeout = timeoutDuration
	}
	releaseMSIExecuteMutex, err := selfservice.WaitForMSIExecuteMutex(msiMutexTimeout)
	if err != nil {
		return &openuem_nats.TaskReport{
			Name:    r.ID,
			StdErr:  err.Error(),
			Failed:  true,
			EndTime: time.Now().Local().Format(time.RFC3339Nano),
		}, nil
	}
	defer releaseMSIExecuteMutex()

	if ensure == "Present" {
		stdout, stderr, timedOut, err := dsc.InstallMSIPackage(path, arguments, logPath, timeoutArgs...)
		if err != nil && !timedOut {
			log.Printf("[ERROR]: could not install MSI package reason: %v", err)
			combinedErr := stderr
			if combinedErr != "" {
				if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
					combinedErr = combinedErr + "\n" + err.Error()
				}
			} else {
				combinedErr = err.Error()
			}
			return &openuem_nats.TaskReport{
				Name:    r.ID,
				StdOut:  stdout,
				StdErr:  combinedErr,
				Timeout: timedOut,
				Failed:  true,
				EndTime: time.Now().Local().Format(time.RFC3339Nano),
			}, nil
		}

		if stderr == "" && !timedOut {
			log.Printf("[INFO]: MSI package has been installed from %s", path)
		}

		taskReport := openuem_nats.TaskReport{
			Name:    r.ID,
			StdOut:  stdout,
			StdErr:  stderr,
			Timeout: timedOut,
			Failed:  timedOut || stderr != "",
			EndTime: time.Now().Local().Format(time.RFC3339Nano),
		}

		if stderr == "" && !timedOut {
			if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
				log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
			}
		}

		return &taskReport, nil

	} else {
		stdout, stderr, timedOut, err := dsc.UninstallMSIPackage(path, arguments, logPath, timeoutArgs...)
		if err != nil && !timedOut {
			log.Printf("[ERROR]: could not uninstall MSI package reason: %v", err)
			combinedErr := stderr
			if combinedErr != "" {
				if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
					combinedErr = combinedErr + "\n" + err.Error()
				}
			} else {
				combinedErr = err.Error()
			}
			return &openuem_nats.TaskReport{
				Name:    r.ID,
				StdOut:  stdout,
				StdErr:  combinedErr,
				Timeout: timedOut,
				Failed:  true,
				EndTime: time.Now().Local().Format(time.RFC3339Nano),
			}, nil
		}

		if stderr == "" && !timedOut {
			log.Printf("[INFO]: MSI package %s has been uninstalled", path)
		}

		taskReport := openuem_nats.TaskReport{
			Name:    r.ID,
			StdOut:  stdout,
			StdErr:  stderr,
			Timeout: timedOut,
			Failed:  timedOut || stderr != "",
			EndTime: time.Now().Local().Format(time.RFC3339Nano),
		}

		if stderr == "" && !timedOut {
			if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
				log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
			}
		}

		return &taskReport, nil
	}
}

type PowerShellTask struct {
	ID        string
	Name      string
	Script    string
	RunConfig string
}

func (a *Agent) PowershellTask(r *wingetcfg.WinGetResource, taskControlPath string, t *dsc.TaskControl, force bool) (*openuem_nats.TaskReport, error) {
	task := PowerShellTask{}

	script, ok := r.Settings["Script"]
	if ok {
		name, ok := r.Settings["Name"]
		if ok {
			id, ok := r.Settings["ID"]
			if ok {
				scriptRun, ok := r.Settings["ScriptRun"]
				task.ID = id.(string)
				task.Name = name.(string)
				task.Script = script.(string)

				if ok {
					task.RunConfig = scriptRun.(string)
				} else {
					task.RunConfig = "once"
				}
			} else {
				log.Println("[ERROR]: could not find ID key in task's settings")
				return nil, errors.New("could not find ID key in task's settings")
			}
		} else {
			log.Println("[ERROR]: could not find Name key in task's settings")
			return nil, errors.New("could not find Name key in task's settings")
		}
	} else {
		log.Println("[ERROR]: could not find Script key in task's settings")
		return nil, errors.New("could not find script key in task's settings")
	}

	timeoutDuration := getTimeoutFromSettings(r.Settings)
	var timeoutArgs []time.Duration
	if timeoutDuration > 0 {
		timeoutArgs = append(timeoutArgs, timeoutDuration)
	}

	taskAlreadySuccessful := slices.Contains(t.Success, task.ID)
	if task.RunConfig == "once" {
		if !taskAlreadySuccessful || force {
			scriptsRun := strings.Split(a.Config.ScriptsRun, ",")
			if !slices.Contains(scriptsRun, task.ID) {
				stdout, stderr, timedOut, err := a.ExecutePowerShellScript(task.Script, timeoutArgs...)
				if err != nil && !timedOut {
					combinedErr := stderr
					if combinedErr != "" {
						if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
							combinedErr = combinedErr + "\n" + err.Error()
						}
					} else {
						combinedErr = err.Error()
					}
					return &openuem_nats.TaskReport{
						Name:    task.ID,
						StdOut:  stdout,
						StdErr:  combinedErr,
						Timeout: timedOut,
						Failed:  true,
						EndTime: time.Now().Local().Format(time.RFC3339Nano),
					}, nil
				}

				if !timedOut {
					log.Printf("[INFO]: powershell script %s run successfully", task.Name)
				}

				taskReport := openuem_nats.TaskReport{
					Name:    task.ID,
					StdOut:  stdout,
					StdErr:  stderr,
					Timeout: timedOut,
					Failed:  timedOut || stderr != "",
					EndTime: time.Now().Local().Format(time.RFC3339Nano),
				}

				if stderr == "" && !timedOut {
					if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
						log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
					}
				}

				return &taskReport, nil
			}
		}
	} else {
		stdout, stderr, timedOut, err := a.ExecutePowerShellScript(task.Script, timeoutArgs...)
		if err != nil && !timedOut {
			combinedErr := stderr
			if combinedErr != "" {
				if err.Error() != "" && !strings.Contains(combinedErr, err.Error()) {
					combinedErr = combinedErr + "\n" + err.Error()
				}
			} else {
				combinedErr = err.Error()
			}
			return &openuem_nats.TaskReport{
				Name:    task.ID,
				StdOut:  stdout,
				StdErr:  combinedErr,
				Timeout: timedOut,
				Failed:  true,
				EndTime: time.Now().Local().Format(time.RFC3339Nano),
			}, nil
		}

		if !timedOut {
			log.Printf("[INFO]: powershell script %s run successfully", task.ID)
		}

		taskReport := openuem_nats.TaskReport{
			Name:    task.ID,
			StdOut:  stdout,
			StdErr:  stderr,
			Timeout: timedOut,
			Failed:  timedOut || stderr != "",
			EndTime: time.Now().Local().Format(time.RFC3339Nano),
		}

		if stderr == "" && !timedOut {
			if err := dsc.SetTaskAsSuccessfull(r.ID, taskControlPath, t); err != nil {
				log.Printf("[INFO]: could not set task %s as successful in JSON control file", r.ID)
			}
		}

		return &taskReport, nil
	}

	return nil, nil
}

func getEnsureKey(r *wingetcfg.WinGetResource) (string, error) {
	value, ok := r.Settings["Ensure"].(string)
	if !ok {
		return "", errors.New("could not find the Ensure key")
	}
	if value != "Present" && value != "Absent" {
		return "", errors.New("unexpected Ensure key: " + value)
	}

	return value, nil
}

func getStringKey(r *wingetcfg.WinGetResource, key string, maxLength int, required bool) (string, error) {
	v, ok := r.Settings[key]
	if !ok {
		if required {
			return "", fmt.Errorf("%s is empty and is required", key)
		}
		return "", nil
	}

	value := v.(string)

	if maxLength > 0 && len(value) > maxLength {
		return "", fmt.Errorf("%s exceeds the %d character limit", key, maxLength)
	}

	return value, nil
}

func getBoolKey(r *wingetcfg.WinGetResource, key string, required bool) (bool, error) {
	v, ok := r.Settings[key]
	if !ok {
		if required {
			return false, fmt.Errorf("%s is empty and is required", key)
		}
		return false, nil
	}

	value := v.(bool)
	if !ok {
		return false, fmt.Errorf("could not find the %s key", key)
	}

	return value, nil
}

func getCommaSeparatedStringKey(r *wingetcfg.WinGetResource, key string, required bool) (string, error) {
	v, ok := r.Settings[key]
	if !ok {
		if required {
			return "", fmt.Errorf("%s is empty and is required", key)
		}
		return "", nil
	}

	values := strings.Split(v.(string), ";")

	csValues := []string{}
	for _, v := range values {
		csValues = append(csValues, fmt.Sprintf("'%s'", v))
	}

	return strings.Join(csValues, ", "), nil
}

func ReadDeploymentNotACK() ([]openuem_nats.DeployAction, error) {
	cwd, err := Getwd()
	if err != nil {
		return nil, err
	}

	filename := filepath.Join(cwd, "pending_acks.json")
	jsonFile, err := os.OpenFile(filename, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, err
	}
	defer jsonFile.Close()

	byteValue, err := io.ReadAll(jsonFile)
	if err != nil {
		return nil, err
	}

	jActions := JSONActions{}
	if len(byteValue) > 0 {
		err = json.Unmarshal(byteValue, &jActions)
		if err != nil {
			return nil, err
		}
		return jActions.Actions, nil
	}

	return []openuem_nats.DeployAction{}, nil
}

func SaveDeploymentsNotACK(actions []openuem_nats.DeployAction) error {
	cwd, err := Getwd()
	if err != nil {
		return err
	}

	filename := filepath.Join(cwd, "pending_acks.json")
	jsonFile, err := os.Create(filename)
	if err != nil {
		return err
	}
	defer jsonFile.Close()

	jActions := JSONActions{}
	jActions.Actions = actions

	byteValue, err := json.MarshalIndent(jActions, "", " ")
	if err != nil {
		return err
	}

	_, err = jsonFile.Write(byteValue)
	if err != nil {
		return err
	}

	return nil
}

func SaveDeploymentNotACK(action openuem_nats.DeployAction) error {
	var actions []openuem_nats.DeployAction
	cwd, err := Getwd()
	if err != nil {
		return err
	}

	filename := filepath.Join(cwd, "pending_acks.json")
	jsonFile, err := os.OpenFile(filename, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return err
	}
	defer jsonFile.Close()

	byteValue, err := io.ReadAll(jsonFile)
	if err != nil {
		return err
	}

	jActions := JSONActions{}

	if len(byteValue) > 0 {
		err = json.Unmarshal(byteValue, &jActions)
		if err != nil {
			return err
		}
		actions = jActions.Actions
	}

	actions = append(actions, action)

	if err := SaveDeploymentsNotACK(actions); err != nil {
		return err
	}

	return nil
}

func (a *Agent) AgentRunTaskSubscribe() error {
	_, err := a.NATSConnection.QueueSubscribe("agent.windowstask."+a.Config.UUID, "openuem-agent-management", func(msg *nats.Msg) {
		var profileConfig openuem_nats.ProfileConfig

		// Unmarshal data
		profileReport := openuem_nats.ProfileReport{
			AgentID: a.Config.UUID,
		}

		if err := yaml.Unmarshal(msg.Data, &profileConfig); err != nil {
			log.Println("[ERROR]: could not unmarshall profile config")
			profileReport.Error = fmt.Sprintf("could not unmarshall profile config %v", err)

			response, err := yaml.Marshal(profileReport)
			if err != nil {
				log.Printf("[ERROR]: could not marshal response to agent.windowstask request, reason: %v", err)
				return
			}

			if err := msg.Respond(response); err != nil {
				log.Printf("[ERROR]: could not send response to agent.windowstask request, reason: %v", err)
				return
			}
			return
		}

		windowsProfileTasksMu.Lock()
		defer windowsProfileTasksMu.Unlock()

		// Read task control file
		cwd, err := openuem_utils.GetWd()
		if err != nil {
			log.Printf("[ERROR]: could not get working directory, reason %v", err)
			return
		}
		taskControlPath := filepath.Join(cwd, "powershell", "tasks.json")
		taskControl, err := dsc.ReadTaskControlFile(taskControlPath)
		profileReport.ProfileID = profileConfig.ProfileID

		if err != nil {
			log.Printf("[ERROR]: tasks control file is not available, reason %v", err)
			return
		}

		cfg, err := yaml.Marshal(profileConfig.WinGetConfig)
		if err != nil {
			log.Printf("[ERROR]: could not marshal YAML file with Windows task configuration, reason: %v", err)

			response, err := json.Marshal(profileReport)
			if err != nil {
				log.Printf("[ERROR]: could not marshal response to agent.windowstask request, reason: %v", err)
				return
			}

			if err := msg.Respond(response); err != nil {
				log.Printf("[ERROR]: could not send response to agent.windowstask request, reason: %v", err)
				return
			}
			return
		}

		// All is fine, we can execute the task and we'll report later
		if err := msg.Respond(nil); err != nil {
			log.Printf("[ERROR]: could not send the response to agent.windowstask message")
		}

		if profileConfig.UnsupportedReason != "" {
			profileReport.Error = profileConfig.UnsupportedReason
			profileReport.Success = false
			_ = a.SendProfileReport(&profileReport)
			return
		}
		tasks, err := a.ApplyConfiguration(profileConfig.ProfileID, cfg, profileConfig.Exclusions, profileConfig.Exclusions, profileConfig.UploadedMSI, nil, taskControl, taskControlPath, true)
		if err != nil {
			log.Println("[ERROR]: could not apply YAML Windows task file")
			profileReport.Error = err.Error()

			// Report if application was successful or not
			if err := a.SendProfileReport(&profileReport); err != nil {
				log.Println("[ERROR]: could not report if profile was applied succesfully or no")
			}
			return
		}

		profileReport.Tasks = tasks
		profileReport.Success = true
		for _, t := range tasks {
			if t.Timeout {
				profileReport.Timeout = true
				profileReport.Success = false
			}
			if t.Failed {
				profileReport.Success = false
			}
		}

		// Report as the task has finished
		if err := a.SendProfileReport(&profileReport); err != nil {
			log.Println("[ERROR]: could not report if profile was applied succesfully or no")
		}

	})

	if err != nil {
		return fmt.Errorf("[ERROR]: could not subscribe to agent windows task execution, reason: %v", err)
	}
	return nil
}

func (a *Agent) RunProfileSubscribe() error {
	_, err := a.NATSConnection.QueueSubscribe("agent.runprofile."+a.Config.UUID, "openuem-agent-management", func(msg *nats.Msg) {
		if err := msg.Respond(nil); err != nil {
			log.Printf("[ERROR]: could not respond to console request to run a profile, reason: %v", err)
		}

		var req openuem_nats.CfgProfiles
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			log.Printf("[ERROR]: could not decode profile request: %v", err)
			return
		}
		req.AgentID = a.Config.UUID
		req.SupportsUploadedMSI = true
		req.SupportsUploadedEXE = true
		data, err := json.Marshal(req)
		if err != nil {
			log.Printf("[ERROR]: could not encode profile request: %v", err)
			return
		}
		msg, err = a.NATSConnection.Request("wingetcfg.profiles", data, 5*time.Minute)
		if err != nil {
			log.Printf("[ERROR]: could not send request to agent worker, reason: %v", err)
			if err := a.Config.SetRestartRequiredFlag(); err != nil {
				log.Printf("[ERROR]: could not set restart required flag, reason: %v\n", err)
				return
			}
			return
		}

		a.ProcessProfileResponse(msg, true)
	})

	if err != nil {
		return fmt.Errorf("[ERROR]: could not subscribe to agent run profile subject, reason: %v", err)
	}
	return nil
}

func (a *Agent) BitLockerForceEscrowSubscribe() error {
	if a.NATSConnection == nil {
		return fmt.Errorf("could not subscribe to BitLocker force escrow, reason: NATS connection is nil")
	}

	subject := openuem_nats.BitLockerForceEscrowSubject(a.Config.UUID)
	_, err := a.NATSConnection.QueueSubscribe(subject, "openuem-agent-management", func(msg *nats.Msg) {
		log.Printf("[INFO]: BitLocker force escrow request received on %s", msg.Subject)

		var req openuem_nats.BitLockerForceEscrowRequest
		if len(msg.Data) > 0 {
			if err := json.Unmarshal(msg.Data, &req); err != nil {
				log.Printf("[WARN]: could not unmarshal BitLocker force escrow request: %v", err)
			}
		}

		escrowedCount, escrowErr := a.PerformBitLockerEscrow(true)
		if escrowErr != nil {
			log.Printf("[ERROR]: BitLocker force escrow failed: %v", escrowErr)
		} else {
			log.Printf("[INFO]: BitLocker force escrow completed successfully, %d keys escrowed", escrowedCount)
		}

		if msg.Reply != "" {
			resp := map[string]interface{}{
				"success":        escrowErr == nil,
				"agent_id":       a.Config.UUID,
				"escrowed_count": escrowedCount,
			}
			if escrowErr != nil {
				resp["error"] = escrowErr.Error()
			}
			respBytes, _ := json.Marshal(resp)
			if err := msg.Respond(respBytes); err != nil {
				log.Printf("[ERROR]: could not respond to BitLocker force escrow message: %v", err)
			}
		}
	})

	if err != nil {
		return fmt.Errorf("could not subscribe to BitLocker force escrow, reason: %w", err)
	}
	return nil
}

func (a *Agent) CheckBitLockerEscrow(force bool) {
	if a.NATSConnection == nil || !a.NATSConnection.IsConnected() {
		return
	}
	svc := bitlocker.NewEscrowService(a.NATSConnection, a.Config.UUID)
	if _, err := svc.CheckAndEscrowKeys(force); err != nil {
		log.Printf("[WARN]: BitLocker escrow check error: %v", err)
	}
}

func (a *Agent) PerformBitLockerEscrow(force bool) (int, error) {
	if a.NATSConnection == nil || !a.NATSConnection.IsConnected() {
		return 0, fmt.Errorf("NATS connection is not ready")
	}
	svc := bitlocker.NewEscrowService(a.NATSConnection, a.Config.UUID)
	return svc.CheckAndEscrowKeys(force)
}

func (a *Agent) StartSelfService() {
	a.setupTrayAutostart()

	consoleURL := a.Config.ConsoleURL
	if consoleURL == "" {
		consoleURL = selfservice.DeriveConsoleURL(a.Config.NATSServers)
		log.Printf("[INFO]: ConsoleURL empty in config, derived fallback ConsoleURL %s from NATSServers", consoleURL)
	}

	// The package API authenticates the agent with the agent services
	// certificate (server.cer/server.key), not the agent certificate used for
	// NATS. Read it now and keep the expected paths even if the certificate is
	// provisioned later.
	a.GetServerCertificate()
	serverCert := a.ServerCertPath
	serverKey := a.ServerKeyPath
	if serverCert == "" || serverKey == "" {
		if wd, err := openuem_utils.GetWd(); err == nil {
			if serverCert == "" {
				serverCert = filepath.Join(wd, "certificates", "server.cer")
			}
			if serverKey == "" {
				serverKey = filepath.Join(wd, "certificates", "server.key")
			}
		}
	}

	selfServiceCfg := selfservice.ServiceConfig{
		ServerCert:     serverCert,
		ServerKey:      serverKey,
		CACert:         a.Config.CACert,
		NATSConn:       a.NATSConnection,
		AgentUUID:      a.Config.UUID,
		ConsoleBaseURL: consoleURL,
		RefreshReport: func() {
			if a.Config.Enabled {
				if r := a.RunReport(); r != nil {
					_ = a.SendReport(r)
				}
			}
		},
	}
	ss, err := selfservice.NewService(selfServiceCfg)
	if err != nil {
		log.Printf("[ERROR]: could not initialize selfservice service: %v", err)
		return
	}
	a.SelfService = ss
	if err := a.SelfService.Start(); err != nil {
		log.Printf("[ERROR]: could not start selfservice service: %v", err)
	}
}

func formatTrayAutostartCommand(targetExe string) string {
	return fmt.Sprintf("\"%s\" -open=false", targetExe)
}

func (a *Agent) setupTrayAutostart() {
	programFiles := os.Getenv("ProgramFiles")
	if programFiles == "" {
		programFiles = `C:\Program Files`
	}
	targetDir := filepath.Join(programFiles, "OpenUEM")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		log.Printf("[WARN]: could not create %s: %v", targetDir, err)
	}

	targetExe := filepath.Join(targetDir, "openuem-tray.exe")

	// Find openuem-tray.exe in agent directory or next to it
	var srcExe string
	cwd, _ := openuem_utils.GetWd()
	execPath, _ := os.Executable()
	candidatePaths := []string{
		filepath.Join(cwd, "openuem-tray.exe"),
		filepath.Join(cwd, "bin", "openuem-tray.exe"),
		filepath.Join(cwd, "cmd", "tray", "openuem-tray.exe"),
	}
	if execPath != "" {
		execDir := filepath.Dir(execPath)
		candidatePaths = append(candidatePaths,
			filepath.Join(execDir, "openuem-tray.exe"),
			filepath.Join(execDir, "bin", "openuem-tray.exe"),
			filepath.Join(execDir, "cmd", "tray", "openuem-tray.exe"),
		)
	}

	for _, cand := range candidatePaths {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			if !strings.EqualFold(filepath.Clean(cand), filepath.Clean(targetExe)) {
				srcExe = cand
				break
			}
		}
	}

	if srcExe != "" {
		if err := copyTrayBinary(srcExe, targetExe); err != nil {
			log.Printf("[WARN]: could not copy tray binary from %s to %s: %v", srcExe, targetExe, err)
		} else {
			log.Printf("[INFO]: copied tray binary from %s to %s", srcExe, targetExe)
		}
	}

	// Hard verification: verify openuem-tray.exe physically exists on disk after copy attempt
	if !verifyTrayBinary(targetExe) {
		return
	}

	// Create registry entry in HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Run
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err != nil {
		log.Printf("[WARN]: could not open Run registry key: %v", err)
	} else {
		defer k.Close()
		runValue := formatTrayAutostartCommand(targetExe)
		if err := k.SetStringValue("OpenUEM Tray", runValue); err != nil {
			log.Printf("[WARN]: could not set OpenUEM Tray run key: %v", err)
		} else {
			log.Printf("[INFO]: registered OpenUEM Tray autostart in HKLM Run key")
		}
	}

	// Create Start Menu and Public Desktop shortcuts
	targetDir = filepath.Dir(targetExe)

	programData := os.Getenv("ProgramData")
	if programData == "" {
		programData = `C:\ProgramData`
	}
	startMenuDir := filepath.Join(programData, `Microsoft\Windows\Start Menu\Programs`)
	_ = os.MkdirAll(startMenuDir, 0755)
	startMenuShortcut := filepath.Join(startMenuDir, "OpenUEM Self-Service.lnk")

	publicDesktop := os.Getenv("PUBLIC")
	if publicDesktop == "" {
		publicDesktop = `C:\Users\Public`
	}
	desktopShortcutDir := filepath.Join(publicDesktop, "Desktop")
	_ = os.MkdirAll(desktopShortcutDir, 0755)
	desktopShortcut := filepath.Join(desktopShortcutDir, "OpenUEM Self-Service.lnk")

	psCmd := fmt.Sprintf(`$ws = New-Object -ComObject WScript.Shell; @('%s', '%s') | ForEach-Object { $dir = Split-Path -Parent $_; if (!(Test-Path $dir)) { New-Item -ItemType Directory -Path $dir -Force | Out-Null }; $s = $ws.CreateShortcut($_); $s.TargetPath = '%s'; $s.WorkingDirectory = '%s'; $s.IconLocation = '%s,0'; $s.Description = 'OpenUEM Self-Service Portal'; $s.Save() }; try { Add-Type -TypeDefinition 'using System; using System.Runtime.InteropServices; public class ShellNotify { [DllImport("shell32.dll")] public static extern void SHChangeNotify(int eventId, int flags, IntPtr item1, IntPtr item2); }'; [ShellNotify]::SHChangeNotify(0x08000000, 0x1000, [IntPtr]::Zero, [IntPtr]::Zero) } catch {}`,
		startMenuShortcut, desktopShortcut, targetExe, targetDir, targetExe)

	if out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd).CombinedOutput(); err != nil {
		log.Printf("[WARN]: could not create self-service shortcuts: %v, output: %s", err, string(out))
	} else {
		log.Printf("[INFO]: created self-service shortcuts in Start Menu (%s) and Public Desktop (%s)", startMenuShortcut, desktopShortcut)
	}

	// Launch openuem-tray.exe in the active desktop user session immediately without relogging
	launchTrayInUserSession(targetExe)
}

func verifyTrayBinary(targetExe string) bool {
	fi, err := os.Stat(targetExe)
	if err != nil || fi.IsDir() {
		log.Printf("[ERROR]: openuem-tray.exe was not found at %s: tray autostart and launch are aborted", targetExe)
		return false
	}
	return true
}

func launchTrayInUserSession(targetExe string) {
	if pid, err := runtime.FindProcessByName("openuem-tray.exe"); err == nil && pid > 0 {
		log.Printf("[INFO]: openuem-tray.exe is already running (PID %d), skipping launch", pid)
		return
	}

	log.Printf("[INFO]: launching openuem-tray.exe in active desktop user session")
	if err := runtime.RunAsUserInBackground(targetExe, []string{"-open=false"}); err != nil {
		log.Printf("[WARN]: could not launch tray in active user session (no active desktop session found?): %v", err)
		return
	}
	log.Printf("[INFO]: openuem-tray.exe successfully launched in active user session")
}

func copyTrayBinary(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}
