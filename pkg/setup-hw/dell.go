package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/cybozu-go/log"
	"github.com/cybozu-go/well"
	"gopkg.in/ini.v1"

	"github.com/cybozu-go/setup-hw/config"
	"github.com/cybozu-go/setup-hw/lib"
)

const (
	racadmPath = "/usr/bin/racadm"

	retryCount = 5
)

func racadm(ctx context.Context, args ...string) (string, error) {
	out, err := lib.CommandOutput(ctx, racadmPath, args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func racadmRetry(ctx context.Context, args ...string) error {
	retries := 0
RETRY:
	_, err := lib.CommandOutput(ctx, racadmPath, args...)
	if err == nil {
		time.Sleep(1 * time.Second)
		return nil
	}

	retries++
	if retries == retryCount {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
	}
	goto RETRY
}

func racadmRetrySilent(ctx context.Context, args ...string) error {
	retries := 0
RETRY:
	cmd := exec.CommandContext(ctx, racadmPath, args...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		time.Sleep(1 * time.Second)
		return nil
	}

	retries++
	if retries == retryCount {
		log.Error("racadm failed", map[string]interface{}{
			log.FnError: err,
			"output":    string(out),
		})
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
	}
	goto RETRY
}

// racadmGetConfig returns a string corresponding to the given key.
// In many cases 'idracadm7 get KEY' returns INI format output,
// but in some cases it returns the value not conforming to INI format.
//
// case1: conform to INI format
//
//	$ sudo idracadm7 get iDRAC.SNMP.AgentEnable
//	[Key=iDRAC.Embedded.1#SNMP.1]
//	AgentEnable=Enabled
//
// case2: not conform to INI format. return only value.
//
//	$ sudo idracadm7 get System.ServerPwr.PSRapidOn
//	Enabled

func racadmGetConfig(ctx context.Context, key string) (string, error) {
	out, err := lib.CommandOutput(ctx, racadmPath, "get", key)
	if err != nil {
		return "", fmt.Errorf("failed to get %s: %w", key, err)
	}

	return parseRacadmGetOutput(string(out), key)
}

func parseRacadmGetOutput(out, key string) (string, error) {
	if !strings.HasPrefix(out, "[") {
		return strings.TrimSpace(out), nil
	}

	cfg, err := ini.Load([]byte(uncommentReadOnly(out, key)))
	if err != nil {
		return "", err
	}

	var sectionName string
	for _, name := range cfg.SectionStrings() {
		if name != ini.DefaultSection {
			sectionName = name
			break
		}
	}

	section := cfg.Section(sectionName)
	keys := section.Keys()
	if len(keys) == 0 {
		return "", errors.New("unexpected output for " + key)
	}

	return keys[0].String(), nil
}

// uncommentReadOnly removes the leading '#' from the line of the given key.
//
// racadm marks read-only attributes with '#'. When getting a single
// read-only attribute, iDRAC9 removes the '#' but iDRAC10 keeps it:
//
//	$ sudo racadm get BIOS.SysSecurity.TpmInfo   # iDRAC10
//	[Key=BIOS.Setup.1-1#SysSecurity]
//	#TpmInfo=Type: 2.0  NTC
//
// The ini parser treats such a line as a comment, so remove the '#' only
// from the line of the requested attribute.
func uncommentReadOnly(out, key string) string {
	name := key[strings.LastIndex(key, ".")+1:]
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		k, _, found := strings.Cut(strings.TrimPrefix(trimmed, "#"), "=")
		if strings.HasPrefix(trimmed, "#") && found && strings.EqualFold(strings.TrimSpace(k), name) {
			lines[i] = trimmed[1:]
		}
	}
	return strings.Join(lines, "\n")
}

// racadmGetConfigs returns a key-value map under the given group key.
// The returned value of 'idracadm7 get KEY' with a group KEY takes
// various forms.
//
// case1: the children are objects and the result contains a section name
//
//	$ sudo idracadm7 get iDRAC.SNMP
//	[Key=iDRAC.Embedded.1#SNMP.1]
//	AgentCommunity=public
//	AgentEnable=Enabled
//	#EngineID=0x0123  # This type of line is ignored!
//
// case2: the children are objects and the result has no section name
//
//	$ sudo idracadm7 get System.ServerPwr
//	GridACurrentCapLimit=1000000
//	GridACurrentCapSetting=Disabled
//
// case3: the children are groups; this is treated as an error
//
//	$ sudo idracadm7 get System
//	ServerOS
//	ServerPwr
//	ServerPwrMon
//
// If you want to get a commented key-value like 'iDRAC.SNMP.EngineID',
// use 'racadmGetConfig()'.

func racadmGetConfigs(ctx context.Context, key string) (map[string]string, error) {
	out, err := lib.CommandOutput(ctx, racadmPath, "get", key)
	if err != nil {
		return nil, fmt.Errorf("failed to get %s: %w", key, err)
	}

	return parseRacadmGetOutputs(out, key)
}

func parseRacadmGetOutputs(out []byte, key string) (map[string]string, error) {
	cfg, err := ini.Load(out)
	if err != nil {
		return nil, err
	}

	sectionName := ini.DefaultSection
	for _, name := range cfg.SectionStrings() {
		if name != ini.DefaultSection {
			sectionName = name
			break
		}
	}

	section := cfg.Section(sectionName)
	return section.KeysHash(), nil
}

// racadmSetConfig check the current value of key and compares it to value.
// If the current value is the same as value, this returns (false, nil).
// Otherwise, this sets key to value and returns (true, nil).
func racadmSetConfig(ctx context.Context, key, value string) (bool, error) {
	cur, err := racadmGetConfig(ctx, key)
	if err != nil {
		return false, err
	}
	if cur == value {
		return false, nil
	}

	err = racadmRetry(ctx, "set", key, value)
	if err != nil {
		return false, fmt.Errorf("failed to set %s: %w", key, err)
	}
	return true, nil
}

// nicSelectionKey returns the key to select the NIC used by iDRAC.
// iDRAC10 replaced iDRAC.NIC.Selection with iDRAC.NIC.SelectionByFQDD.
func nicSelectionKey(product lib.Product) string {
	if product.Is17G() {
		return "iDRAC.NIC.SelectionByFQDD"
	}
	return "iDRAC.NIC.Selection"
}

// dnsRacNameKey returns the key of the DNS name of iDRAC.
// iDRAC10 moved DNSRacName from the iDRAC.NIC group to the iDRAC.Network group.
func dnsRacNameKey(product lib.Product) string {
	if product.Is17G() {
		return "iDRAC.Network.DNSRacName"
	}
	return "iDRAC.NIC.DNSRacName"
}

// supportsPSRapidOn returns false for 17G servers, which do not have
// System.ServerPwr.PSRapidOn.
func supportsPSRapidOn(product lib.Product) bool {
	return !product.Is17G()
}

// supportsPluginType returns false for 17G servers, where
// iDRAC.VirtualConsole.PluginType is deprecated and may be removed.
func supportsPluginType(product lib.Product) bool {
	return !product.Is17G()
}

func waitKeys(product lib.Product) []string {
	keys := []string{
		"BIOS.SysProfileSettings.SysProfile",
		"BIOS.ProcSettings.LogicalProc",
		"BIOS.SysSecurity.TpmInfo",
	}
	if supportsPSRapidOn(product) {
		keys = append(keys, "System.ServerPwr.PSRapidOn")
	}
	keys = append(keys,
		"System.ThermalSettings.FanSpeedOffset",
		"iDRAC.SNMP.AgentEnable",
		nicSelectionKey(product),
		"iDRAC.IPv4.DHCPEnable",
		"iDRAC.IPv4.Address",
		"iDRAC.IPv4.Netmask",
		"iDRAC.IPv4.Gateway",
		dnsRacNameKey(product),
		"iDRAC.IPMILan.PrivLimit",
		"iDRAC.IPMILan.Enable",
	)
	if supportsPluginType(product) {
		keys = append(keys, "iDRAC.VirtualConsole.PluginType")
	}
	return keys
}

func iDRACWait(ctx context.Context, product lib.Product) error {
	log.Info("waiting iDRAC...", nil)
	var lastErr error
	for i := 0; i < 60; i++ {
		out, err := racadm(ctx, "get", "iDRAC.Info.Name")
		if err != nil {
			lastErr = fmt.Errorf("failed to get iDRAC.Info.Name: %w", err)
			goto NOTREADY
		}
		if !strings.Contains(out, "Name=iDRAC") {
			lastErr = fmt.Errorf("unexpected output for iDRAC.Info.Name: %q", strings.TrimSpace(out))
			goto NOTREADY
		}

		for _, key := range waitKeys(product) {
			_, err := racadmGetConfig(ctx, key)
			if err != nil {
				lastErr = err
				goto NOTREADY
			}
		}
		return nil

	NOTREADY:
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	return fmt.Errorf("giving up waiting for iDRAC: %w", lastErr)
}

type dellConfigurator struct {
	addressConfig *config.AddressConfig
	userConfig    *config.UserConfig
	product       lib.Product
	queued        bool
}

func (dc *dellConfigurator) Run(ctx context.Context) error {
	product, err := lib.DetectProduct()
	if err != nil {
		return err
	}
	dc.product = product

	if err := iDRACWait(ctx, dc.product); err != nil {
		return err
	}

	// for extra safety
	time.Sleep(1 * time.Minute)

	out, err := racadm(ctx, "jobqueue", "view")
	if err != nil {
		return fmt.Errorf("failed to view job queue: %w", err)
	}
	if strings.Contains(out, "Status=Scheduled") {
		dc.queued = true
		log.Warn("scheduled jobs exist", map[string]interface{}{
			"output": out,
		})
		return errors.New("scheduled jobs are queued")
	}

	if err := dc.configBIOS(ctx); err != nil {
		return err
	}
	if err := dc.configSystem(ctx); err != nil {
		return err
	}
	if err := dc.configiDRAC(ctx); err != nil {
		return err
	}

	if dc.queued {
		if _, err = racadm(ctx, "jobqueue", "create", "BIOS.Setup.1-1"); err != nil {
			return fmt.Errorf("failed to create job queue: %w", err)
		}
	}

	return nil
}

func (dc *dellConfigurator) enqueueConfig(ctx context.Context, key, value string) error {
	updated, err := racadmSetConfig(ctx, key, value)
	if err != nil {
		return err
	}
	if updated {
		dc.queued = true
	}
	return nil
}

func (dc *dellConfigurator) configBIOS(ctx context.Context) error {
	if err := dc.configPerformance(ctx); err != nil {
		return err
	}
	if err := dc.configProcessor(ctx); err != nil {
		return err
	}
	if err := dc.configTpm(ctx); err != nil {
		return err
	}
	return nil
}

func (dc *dellConfigurator) configPerformance(ctx context.Context) error {
	switch dc.product {
	case lib.R6525, lib.R7525, lib.R7615:
		return dc.enqueueConfig(ctx, "BIOS.SysProfileSettings.SysProfile", "PerfPerWattOptimizedOs")
	case lib.R6615, lib.R6625, lib.R6715, lib.R5715: // In 16G and later servers, we cannot disable power saving function even if we set cpu-governor. We need set System Profile to Performance.
		return dc.enqueueConfig(ctx, "BIOS.SysProfileSettings.SysProfile", "PerfOptimized")
	default:
		log.Warn("unsupported product, skipping setting of SysProfile", map[string]interface{}{
			"product": dc.product,
		})
		return nil
	}
}

func (dc *dellConfigurator) configProcessor(ctx context.Context) error {
	err := dc.enqueueConfig(ctx, "BIOS.ProcSettings.LogicalProc", "Disabled")
	if err != nil {
		return err
	}

	switch dc.product {
	case lib.R6525, lib.R7525:
		cpu, err := lib.CountCPUs()
		if err != nil {
			return err
		}
		memory, err := lib.CountMemoryModules(ctx)
		if err != nil {
			return err
		}
		if cpu == 0 || memory%cpu != 0 {
			return fmt.Errorf("invalid number of CPUs or memory modules, cpu: %d, memory: %d", cpu, memory)
		}
		memoryPerCPU := memory / cpu
		// r6525: https://www.dell.com/support/manuals/ja-jp/poweredge-r6525/r6525_ism_pub/%E3%83%A1%E3%83%A2%E3%83%AA%E3%83%BC-%E3%83%A2%E3%82%B8%E3%83%A5%E3%83%BC%E3%83%AB%E5%8F%96%E3%82%8A%E4%BB%98%E3%81%91%E3%82%AC%E3%82%A4%E3%83%89%E3%83%A9%E3%82%A4%E3%83%B3?guid=guid-80b1c1ad-14b7-4dd6-b122-abb0c82bd3e8&lang=ja-jp
		// r7525: https://www.dell.com/support/manuals/ja-jp/poweredge-r7525/r7525_ism_pub/%E3%83%A1%E3%83%A2%E3%83%AA%E3%83%BC-%E3%83%A2%E3%82%B8%E3%83%A5%E3%83%BC%E3%83%AB%E5%8F%96%E3%82%8A%E4%BB%98%E3%81%91%E3%82%AC%E3%82%A4%E3%83%89%E3%83%A9%E3%82%A4%E3%83%B3?guid=guid-80b1c1ad-14b7-4dd6-b122-abb0c82bd3e8&lang=ja-jp
		nps := map[int]string{
			1:  "4",
			2:  "4",
			3:  "4",
			4:  "1",
			5:  "4",
			6:  "4",
			7:  "4",
			8:  "4", // The optimal value for 8 is "0". We set "4" in order to treat dies == NUMA nodes and avoid cross-die pinning under current K8s Topology Manager. It may be changed in further release of K8s.
			9:  "4",
			10: "4",
			11: "4",
			12: "2",
			13: "4",
			14: "4",
			15: "4",
			16: "0",
		}
		npsVal, ok := nps[memoryPerCPU]
		if !ok {
			log.Warn("invalid number of memory modules per number of CPUs. Set the default value for NumaNodesPerSocket.", map[string]interface{}{
				"cpu":    cpu,
				"memory": memory,
			})
			npsVal = "1"
		}
		if npsVal == "0" && cpu == 1 {
			npsVal = "1"
		}
		return dc.enqueueConfig(ctx, "BIOS.ProcSettings.NumaNodesPerSocket", npsVal)
	case lib.R6615, lib.R7615, lib.R6625, lib.R6715, lib.R5715:
		return dc.enqueueConfig(ctx, "BIOS.ProcSettings.NumaNodesPerSocket", "1")
	default:
		return nil
	}
}

func (dc *dellConfigurator) configTpm(ctx context.Context) error {
	val, err := racadmGetConfig(ctx, "BIOS.SysSecurity.TpmInfo")
	if err != nil {
		return err
	}
	switch {
	case strings.Contains(val, "2.0"):
		return dc.enqueueConfig(ctx, "BIOS.SysSecurity.TpmSecurity", "On")
	case strings.Contains(val, "1.2"):
		if err := dc.enqueueConfig(ctx, "BIOS.SysSecurity.TpmSecurity", "OnPbm"); err != nil {
			return err
		}
		key := "BIOS.SysSecurity.TpmStatus"
		val, err := racadmGetConfig(ctx, key)
		if err != nil {
			return err
		}
		if val == "Enabled, Activated" {
			return nil
		}
		return dc.configTpmCommand(ctx, "Activate")
	}

	log.Warn("tpm not found", map[string]interface{}{
		"tpminfo": val,
	})
	return nil
}

func (dc *dellConfigurator) configTpmCommand(ctx context.Context, action string) error {
	return dc.enqueueConfig(ctx, "BIOS.SysSecurity.TpmCommand", action)
}

func (dc *dellConfigurator) configSystem(ctx context.Context) error {
	if err := dc.configPowerSupply(ctx); err != nil {
		return err
	}
	if err := dc.configFanSpeed(ctx); err != nil {
		return err
	}
	return nil
}

func (dc *dellConfigurator) configPowerSupply(ctx context.Context) error {
	if !supportsPSRapidOn(dc.product) {
		return nil
	}
	_, err := racadmSetConfig(ctx, "System.ServerPwr.PSRapidOn", "Disabled")
	return err
}

// configFanSpeed adjusts fan speed calculation algorithm.
// ref: https://www.dell.com/support/article/us/en/04/sln283419/adjusting-fan-speed-offset-in-dell-poweredge-12th-generation-servers?lang=en
func (dc *dellConfigurator) configFanSpeed(ctx context.Context) error {
	key := "System.ThermalSettings.FanSpeedOffset"
	val, err := racadmGetConfig(ctx, key)
	if err != nil {
		return err
	}

	if val == "Low" {
		return nil
	}

	if err := racadmRetry(ctx, "set", key, "0"); err != nil {
		return fmt.Errorf("failed to set %s: %w", key, err)
	}
	return nil
}

func (dc *dellConfigurator) configiDRAC(ctx context.Context) error {
	if err := dc.configTimeServer(ctx); err != nil {
		return err
	}
	if err := dc.configSNMP(ctx); err != nil {
		return err
	}
	if err := dc.configNIC(ctx); err != nil {
		return err
	}
	if err := dc.configIPMI(ctx); err != nil {
		return err
	}
	if err := dc.configUsers(ctx); err != nil {
		return err
	}
	if err := dc.configVirtualConsole(ctx); err != nil {
		return err
	}
	if err := dc.configWebServer(ctx); err != nil {
		return err
	}
	if err := dc.acceptEULA(ctx); err != nil {
		return err
	}
	if err := dc.configPCIeVDM(ctx); err != nil {
		return err
	}
	return nil
}

func (dc *dellConfigurator) acceptEULA(ctx context.Context) error {
	/*
		If we have already accepted EULA, we will get the following message:
		    SRV074: The SupportAssist End User License Agreement (EULA)is accepted by iDRAC user root
		    via iDRAC interface RACADM
	*/
	out, err := racadm(ctx, "supportassist", "geteulastatus")
	if err != nil {
		return fmt.Errorf("failed to get status EULA by racadm command: %w", err)
	}
	if strings.Contains(out, "SRV074:") {
		// already accepted
		return nil
	}

	_, err = racadm(ctx, "supportassist", "accepteula")
	if err != nil {
		return fmt.Errorf("failed to accept EULA by racadm command: %w", err)
	}
	return nil
}

func (dc *dellConfigurator) configSNMP(ctx context.Context) error {
	_, err := racadmSetConfig(ctx, "iDRAC.SNMP.AgentEnable", "Enabled")
	return err
}

func (dc *dellConfigurator) configNIC(ctx context.Context) error {
	if _, err := racadmSetConfig(ctx, nicSelectionKey(dc.product), "Dedicated"); err != nil {
		return err
	}
	if _, err := racadmSetConfig(ctx, "iDRAC.IPv4.DHCPEnable", "Disabled"); err != nil {
		return err
	}
	cfg := dc.addressConfig.IPv4
	if _, err := racadmSetConfig(ctx, "iDRAC.IPv4.Address", cfg.Address); err != nil {
		return err
	}
	if _, err := racadmSetConfig(ctx, "iDRAC.IPv4.Netmask", cfg.Netmask); err != nil {
		return err
	}
	if _, err := racadmSetConfig(ctx, "iDRAC.IPv4.Gateway", cfg.Gateway); err != nil {
		return err
	}
	hname, err := os.Hostname()
	if err != nil {
		return err
	}
	if _, err := racadmSetConfig(ctx, dnsRacNameKey(dc.product), hname+"-idrac"); err != nil {
		return err
	}
	for _, key := range osBMCKeys(dc.product) {
		if _, err := racadmSetConfig(ctx, key, "Disabled"); err != nil {
			return err
		}
	}

	return nil
}

// osBMCKeys returns the keys to disable OS to iDRAC pass-through.
// iDRAC10 replaced iDRAC.OS-BMC.AdminState with a switch for each pass-through path.
func osBMCKeys(product lib.Product) []string {
	if product.Is17G() {
		return []string{"iDRAC.OS-BMC.LomP2PEnable", "iDRAC.OS-BMC.UsbP2PEnable"}
	}
	return []string{"iDRAC.OS-BMC.AdminState"}
}

func (dc *dellConfigurator) configIPMI(ctx context.Context) error {
	if _, err := racadmSetConfig(ctx, "iDRAC.IPMILan.PrivLimit", "3"); err != nil {
		return err
	}
	key := "iDRAC.IPMILan.Enable"
	value, err := racadmGetConfig(ctx, key)
	if err != nil {
		return err
	}
	if value == "Enabled" {
		return nil
	}

	if err := racadmRetry(ctx, "set", key, "1"); err != nil {
		return fmt.Errorf("failed to set %s: %w", key, err)
	}
	return nil
}

func (dc *dellConfigurator) configTimeServer(ctx context.Context) error {
	// Set time zone
	if _, err := racadmSetConfig(ctx, "iDRAC.Time.Timezone", "UTC"); err != nil {
		return err
	}

	// Enable refer to time-servers
	if _, err := racadmSetConfig(ctx, "iDRAC.NTPConfigGroup.NTPEnable", "Enabled"); err != nil {
		return err
	}

	// Set time-servers
	type timeServer struct {
		timeServer string
		ipAddress  string
	}
	// 10.71.255.6: Active boot server's VIP
	// 10.71.255.1: bootserver's VIP (1)
	// 10.71.255.3: bootserver's VIP (3)
	timeServers := []timeServer{
		{
			timeServer: "iDRAC.NTPConfigGroup.NTP1",
			ipAddress:  "10.71.255.6",
		},
		{
			timeServer: "iDRAC.NTPConfigGroup.NTP2",
			ipAddress:  "10.71.255.1",
		},
		{
			timeServer: "iDRAC.NTPConfigGroup.NTP3",
			ipAddress:  "10.71.255.3",
		},
	}
	for _, ts := range timeServers {
		if _, err := racadmSetConfig(ctx, ts.timeServer, ts.ipAddress); err != nil {
			return err
		}
	}
	return nil
}

func (dc *dellConfigurator) configPCIeVDM(ctx context.Context) error {
	// Disable PCIe VDM to prevent NIC firmware updates from
	// being applied while the host is running.
	_, err := racadmSetConfig(ctx, "iDRAC.PCIeVDM.Enable", "Disabled")
	return err
}

const (
	// idrac10MaxRoles is the number of iDRAC.Roles.N entries on iDRAC10.
	idrac10MaxRoles = 32

	// adminPrivilege is the privilege of the predefined "Administrator" role.
	adminPrivilege = "0x1ff"
	adminRole      = "Administrator"
)

// configRole returns the name of the iDRAC10 role that has priv.
//
// iDRAC10 assigns privileges to a user through a role (iDRAC.Users.N.Role)
// instead of iDRAC.Users.N.Privilege. The predefined Administrator role is
// used for the full privilege. For other privileges, a custom role named
// after the user is created in iDRAC.Roles.N, or updated if it exists.
func (dc *dellConfigurator) configRole(ctx context.Context, user, priv string) (string, error) {
	if priv == adminPrivilege {
		return adminRole, nil
	}

	var target, empty string
	for i := 1; i <= idrac10MaxRoles; i++ {
		prefix := fmt.Sprintf("iDRAC.Roles.%d.", i)
		name, err := racadmGetConfig(ctx, prefix+"Name")
		if err != nil {
			return "", err
		}
		if name == user {
			target = prefix
			break
		}
		if name == "" && empty == "" {
			empty = prefix
		}
	}
	if target == "" {
		if empty == "" {
			return "", fmt.Errorf("no free iDRAC role entry for %s", user)
		}
		target = empty
		if _, err := racadmSetConfig(ctx, target+"Name", user); err != nil {
			return "", err
		}
	}
	if _, err := racadmSetConfig(ctx, target+"Privileges", priv); err != nil {
		return "", err
	}
	return user, nil
}

// configUser creates/updates an iDRAC user with specified parameters
//
// On 17G servers, priv is set to a role (see configRole) and
// password.hash_salt is used instead of password.hash and password.salt.
//
// priv is the bitwise OR of the following privileges:
// - 0x001 Login
// - 0x002 Configure
// - 0x004 Configure Users
// - 0x008 Logs
// - 0x010 System Control
// - 0x020 Access Virtual Console
// - 0x040 Access Virtual Media
// - 0x080 System Operations
// - 0x100 Debug
//
// ipmiPriv is one of the following privileges:
// - 1 Callback level
// - 2 User level
// - 3 Operator level
// - 4 Administrator level
// - 5 OEM Proprietary level
// - 15 No access
func (dc *dellConfigurator) configUser(ctx context.Context, idx, name, priv, ipmiPriv string, cred config.Credentials) error {
	prefix := "iDRAC.Users." + idx + "."
	if _, err := racadmSetConfig(ctx, prefix+"Username", name); err != nil {
		return err
	}
	switch {
	case cred.Password.Raw != "":
		if err := racadmRetrySilent(ctx, "set", prefix+"Password", cred.Password.Raw); err != nil {
			return err
		}
	case dc.product.Is17G():
		if cred.Password.HashSalt == "" {
			return fmt.Errorf("password.raw or password.hash_salt is required for %s on 17G servers", name)
		}
		cur, err := racadmGetConfig(ctx, prefix+"PasswordHashSalt")
		if err != nil {
			return err
		}
		if cur != cred.Password.HashSalt {
			if err := racadmRetrySilent(ctx, "set", prefix+"PasswordHashSalt", cred.Password.HashSalt); err != nil {
				return err
			}
		}
	default:
		if _, err := racadmSetConfig(ctx, prefix+"SHA256Password", cred.Password.Hash); err != nil {
			return err
		}
		if _, err := racadmSetConfig(ctx, prefix+"SHA256PasswordSalt", cred.Password.Salt); err != nil {
			return err
		}
	}

	if dc.product.Is17G() {
		role, err := dc.configRole(ctx, name, priv)
		if err != nil {
			return err
		}
		if _, err := racadmSetConfig(ctx, prefix+"Role", role); err != nil {
			return err
		}
	} else {
		if _, err := racadmSetConfig(ctx, prefix+"Privilege", priv); err != nil {
			return err
		}
	}
	if _, err := racadmSetConfig(ctx, prefix+"IpmiLanPrivilege", ipmiPriv); err != nil {
		return err
	}
	if _, err := racadmSetConfig(ctx, prefix+"IpmiSerialPrivilege", ipmiPriv); err != nil {
		return err
	}
	if _, err := racadmSetConfig(ctx, prefix+"Enable", "Enabled"); err != nil {
		return err
	}

	return nil
}

func (dc *dellConfigurator) configUsers(ctx context.Context) error {
	if err := dc.configUser(ctx, "2", "root", "0x1ff", "4", dc.userConfig.Root); err != nil {
		return err
	}
	if err := dc.configUser(ctx, "3", "support", "0x11", "15", dc.userConfig.Support); err != nil {
		return err
	}
	if err := dc.configUser(ctx, "4", "power", "0x11", "3", dc.userConfig.Power); err != nil {
		return err
	}
	if err := dc.configUser(ctx, "5", "repair", "0x13", "15", dc.userConfig.Repair); err != nil {
		return err
	}
	return nil
}

func (dc *dellConfigurator) configVirtualConsole(ctx context.Context) error {
	if !supportsPluginType(dc.product) {
		return nil
	}
	_, err := racadmSetConfig(ctx, "iDRAC.VirtualConsole.PluginType", "2")
	return err
}

func (dc *dellConfigurator) configWebServer(ctx context.Context) error {
	keys, err := racadmGetConfigs(ctx, "iDRAC.WebServer")
	if err != nil {
		return err
	}
	if _, ok := keys["HostHeaderCheck"]; !ok {
		return nil
	}
	_, err = racadmSetConfig(ctx, "iDRAC.WebServer.HostHeaderCheck", "Disabled")
	return err
}

// setupDell configures BIOS and iDRAC for Dell servers.
func setupDell(ac *config.AddressConfig, uc *config.UserConfig) (bool, error) {
	_, err := os.Stat(racadmPath)
	if err != nil {
		return false, err
	}

	configurator := &dellConfigurator{
		addressConfig: ac,
		userConfig:    uc,
	}
	well.Go(configurator.Run)
	well.Stop()
	err = well.Wait()
	if err != nil {
		return false, err
	}

	return configurator.queued, nil
}
