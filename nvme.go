/*
 *
 * Copyright © 2022-2025 Dell Inc. or its subsidiaries. All Rights Reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *   http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package gobrick

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	csmlog "github.com/dell/csmlog"
	"github.com/dell/gobrick/internal/logger"
	intmultipath "github.com/dell/gobrick/internal/multipath"
	intpowerpath "github.com/dell/gobrick/internal/powerpath"
	intscsi "github.com/dell/gobrick/internal/scsi"
	"github.com/dell/gobrick/internal/tracer"
	wrp "github.com/dell/gobrick/internal/wrappers"
	"github.com/dell/gobrick/pkg/multipath"
	"github.com/dell/gobrick/pkg/powerpath"
	"github.com/dell/gobrick/pkg/scsi"
	"github.com/dell/gonvme"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

const (
	// NVMeWaitDeviceTimeoutDefault - NVMe default device time out
	NVMeWaitDeviceTimeoutDefault = time.Second * 30

	// NVMeWaitDeviceRegisterTimeoutDefault - NVMe default device register timeout
	NVMeWaitDeviceRegisterTimeoutDefault = time.Second * 10

	// NVMeMaxParallelOperationsDefault - max parallen NVMe operations
	NVMeMaxParallelOperationsDefault = 5

	// NVMePortDefault - NVMe TCP port
	NVMePortDefault = ":4420"

	// PowerMaxOUIPrefix - PowerMax format 6 OUI prefix
	PowerMaxOUIPrefix = "6000097"

	// PowerStoreOUIPrefix - PowerStore format 6 OUI prefix
	PowerStoreOUIPrefix = "68ccf09"
)

// NVMeConnectorParams - type definition for NVMe connector params
type NVMeConnectorParams struct {
	// nvmeLib command will run from this chroot
	Chroot string

	// NVMeCLIPath is an optional absolute nvme-cli binary path checked before the
	// gonvme default locations; empty or whitespace-only means not configured
	NVMeCLIPath string

	// timeouts
	// how long to wait for nvme session to become active after login
	WaitDeviceTimeout                      time.Duration
	WaitDeviceRegisterTimeout              time.Duration
	FailedSessionMinimumLoginRetryInterval time.Duration
	MultipathFlushTimeout                  time.Duration
	MultipathFlushRetryTimeout             time.Duration

	MultipathFlushRetries int
	MaxParallelOperations int
}

// DevicePathResult - placeholder for nvme devicepaths
type DevicePathResult struct {
	devicePaths []string
	nguid       string
}

// FCHBAInfo holds information about host NVMe/FC ports
type FCHBAInfo struct {
	PortName string
	NodeName string
}

// NewNVMeConnector - get new NVMeConnector
func NewNVMeConnector(params NVMeConnectorParams) *NVMeConnector {
	mp := multipath.NewMultipath(params.Chroot)
	pp := powerpath.NewPowerpath(params.Chroot)
	s := scsi.NewSCSI(params.Chroot)

	conn := &NVMeConnector{
		multipath: mp,
		powerpath: pp,
		scsi:      s,
		filePath:  &wrp.FilepathWrapper{},
		os:        &wrp.OSWrapper{},
		baseConnector: newBaseConnector(mp, pp, s,
			baseConnectorParams{
				MultipathFlushTimeout:      params.MultipathFlushTimeout,
				MultipathFlushRetryTimeout: params.MultipathFlushRetryTimeout,
				MultipathFlushRetries:      params.MultipathFlushRetries,
			}),
	}

	nvmeOpts := make(map[string]string)
	nvmeOpts["chrootDirectory"] = params.Chroot
	if cliPath := strings.TrimSpace(params.NVMeCLIPath); cliPath != "" {
		nvmeOpts[gonvme.NVMeCLIBinaryPath] = cliPath
	}

	conn.nvmeLib = gonvme.NewNVMe(nvmeOpts)

	// always try to use manual session management first
	conn.manualSessionManagement = true

	// timeouts
	setTimeouts(&conn.waitDeviceTimeout,
		params.WaitDeviceTimeout, NVMeWaitDeviceTimeoutDefault)
	setTimeouts(&conn.waitDeviceRegisterTimeout,
		params.WaitDeviceRegisterTimeout, NVMeWaitDeviceRegisterTimeoutDefault)

	conn.loginLock = newRateLock()

	maxParallelOperations := params.MaxParallelOperations
	if maxParallelOperations == 0 {
		maxParallelOperations = NVMeMaxParallelOperationsDefault
	}
	conn.limiter = semaphore.NewWeighted(int64(maxParallelOperations))
	conn.singleCall = &singleflight.Group{}
	return conn
}

// NVMeConnector - type defenition for NVMe connector
type NVMeConnector struct {
	baseConnector *baseConnector
	multipath     intmultipath.Multipath
	powerpath     intpowerpath.Powerpath
	scsi          intscsi.SCSI
	nvmeLib       wrp.NVMe

	manualSessionManagement bool

	// timeouts
	waitDeviceTimeout         time.Duration
	waitDeviceRegisterTimeout time.Duration

	loginLock  *rateLock
	limiter    *semaphore.Weighted
	singleCall *singleflight.Group

	// wrappers
	filePath wrp.LimitedFilepath
	os       wrp.LimitedOS
}

// NVMeTargetInfo - Placeholder for NVMe targets
type NVMeTargetInfo struct {
	Portal    string
	Target    string
	NetworkID string
}

// NVMeVolumeInfo - placeholder for NVMe volume
type NVMeVolumeInfo struct {
	Targets []NVMeTargetInfo
	WWN     string
}

func singleCallKeyForNVMeTargets(info NVMeVolumeInfo) string {
	data := make([]string, len(info.Targets))
	for i, t := range info.Targets {
		target := strings.Join([]string{t.Portal, t.Target}, ":")
		data[i] = target
	}
	return strings.Join(data, ",")
}

// ConnectVolume - connect to nvme volume
func (c *NVMeConnector) ConnectVolume(ctx context.Context, info NVMeVolumeInfo, useFC bool) (Device, error) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.ConnectVolume")()
	if err := c.limiter.Acquire(ctx, 1); err != nil {
		return Device{}, errors.New("too many parallel operations. try later")
	}
	defer c.limiter.Release(1)
	addDefaultNVMePortToVolumeInfoPortals(&info)

	if err := c.validateNVMeVolumeInfo(ctx, &info); err != nil {
		return Device{}, err
	}

	ret, err, _ := c.singleCall.Do(
		singleCallKeyForNVMeTargets(info),
		func() (interface{}, error) { return c.checkNVMeSessions(ctx, info) })
	if err != nil {
		return Device{}, err
	}
	sessions := ret.([]gonvme.NVMESession)

	ret, _, _ = c.singleCall.Do(
		"IsDaemonRunning",
		func() (interface{}, error) { return c.multipath.IsDaemonRunning(ctx), nil })
	multipathIsEnabled := ret.(bool)

	var d Device

	if multipathIsEnabled {
		logger.Info(ctx, "start multipath device connection")
		d, err = c.connectMultipathDevice(ctx, sessions, info, useFC)
		if err != nil {
			logger.Info(ctx, "start single device connection")
			d, err = c.connectSingleDevice(ctx, info, useFC)
		}
	} else {
		logger.Info(ctx, "start single device connection")
		d, err = c.connectSingleDevice(ctx, info, useFC)
	}

	if err == nil {
		if c.scsi.CheckDeviceIsValid(ctx, path.Join("/dev/", d.Name)) {
			return d, nil
		}
		msg := fmt.Sprintf("device %s found but failed to read data from it", d.Name)
		logger.Error(ctx, "%s", msg)
		err = errors.New(msg)
	}
	logger.Error(ctx, "failed to connect volume, try to cleanup: %s", err.Error())
	_ = c.cleanConnection(ctx, true, info)
	return Device{}, err
}

// DisconnectVolume - disconnect a given nvme volume
func (c *NVMeConnector) DisconnectVolume(ctx context.Context, info NVMeVolumeInfo) error {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.DisconnectVolume")()
	if err := c.limiter.Acquire(ctx, 1); err != nil {
		return errors.New("too many parallel operations. try later")
	}
	defer c.limiter.Release(1)
	addDefaultNVMePortToVolumeInfoPortals(&info)
	return c.cleanConnection(ctx, false, info)
}

// DisconnectVolumeByDeviceName - disconnect from a given device
func (c *NVMeConnector) DisconnectVolumeByDeviceName(ctx context.Context, name string) error {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.DisconnectVolumeByDeviceName")()
	if err := c.limiter.Acquire(ctx, 1); err != nil {
		return errors.New("too many parallel operations. try later")
	}
	defer c.limiter.Release(1)
	return c.baseConnector.disconnectNVMEDevicesByDeviceName(ctx, name)
}

// GetInitiatorName - returns nqn
func (c *NVMeConnector) GetInitiatorName(ctx context.Context) ([]string, error) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.GetInitiatorName")()
	logger.Info(ctx, "get initiator name")
	data, err := c.nvmeLib.GetInitiators("")
	if err != nil {
		logger.Error(ctx, "failed to read initiator name: %s", err.Error())
		return nil, err
	}
	logger.Info(ctx, "initiator name is: %s", data)
	return data, nil
}

func addDefaultNVMePortToVolumeInfoPortals(info *NVMeVolumeInfo) {
	for i, t := range info.Targets {
		if !strings.Contains(t.Portal, ":") {
			info.Targets[i].Portal += NVMePortDefault
		}
	}
}

func (c *NVMeConnector) cleanConnection(ctx context.Context, force bool, info NVMeVolumeInfo) error {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.cleanConnection")()
	var devices []string
	wwn := info.WWN

	DevicePathsAndNamespaces, err := c.nvmeLib.ListNVMeDeviceAndNamespace()
	if err != nil {
		logger.Error(ctx, "Couldn't find the nvme namespaces %s", err.Error())
	}
	var devicePath string
	var namespace string
	logger.Debug(ctx, "DevicePathsAndNamespaces: %s", DevicePathsAndNamespaces)
	for _, DevicePathAndNamespace := range DevicePathsAndNamespaces {
		devicePath = DevicePathAndNamespace.DevicePath
		namespace = DevicePathAndNamespace.Namespace
		nguid, newnamespace, _ := c.nvmeLib.GetNVMeDeviceData(devicePath)
		logger.Debug(ctx, "nguid: %s, wwn: %s, newnamespace: %s, namespace: %s", nguid, wwn, newnamespace, namespace)
		if c.wwnMatches(nguid, wwn) && namespace == newnamespace {
			devices = append(devices, devicePath)
		}
	}
	if len(devices) == 0 {
		return nil
	}
	return c.baseConnector.cleanNVMeDevices(ctx, force, devices, wwn)
}

func (c *NVMeConnector) connectSingleDevice(ctx context.Context, info NVMeVolumeInfo, useFC bool) (Device, error) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.connectSingleDevice")()
	devCH := make(chan DevicePathResult)
	wg := sync.WaitGroup{}
	discoveryCtx, cFunc := context.WithTimeout(ctx, c.waitDeviceTimeout)
	defer cFunc()

	wg.Add(1)
	go c.discoverDevice(discoveryCtx, &wg, devCH, info, useFC)
	// for non blocking wg wait
	wgCH := make(chan struct{})
	go func() {
		wg.Wait()
		close(wgCH)
	}()

	var devices []string
	var discoveryComplete, lastTry bool
	var endTime time.Time
	wwn := info.WWN

	for {
		// get discovered devices
		select {
		case <-ctx.Done():
			return Device{}, errors.New("connectSingleDevice canceled")
		default:
		}
		devices, nguid := readNVMeDevicesFromResultCH(discoveryCtx, devCH, devices)
		// check all discovery gorutines finished
		if !discoveryComplete {
			select {
			case <-wgCH:
				discoveryComplete = true
				logger.Info(ctx, "all discovery goroutines complete")
			default:
				logger.Info(ctx, "discovery goroutines are still running")
			}
		}
		if discoveryComplete && len(devices) == 0 {
			msg := "discovery complete but devices not found"
			logger.Error(ctx, "%s", msg)
			return Device{}, errors.New(msg)
		}
		if wwn == "" && len(devices) != 0 {
			msg := "invalid WWN provided"
			logger.Error(ctx, "%s", msg)
			return Device{}, errors.New(msg)
		}
		if wwn != "" && nguid != "" {
			if len(devices) > 1 {
				logger.Debug(ctx, "Multiple nvme devices found for the given wwn %s", wwn)
			}
			return Device{Name: devices[0], WWN: wwn}, nil
		}
		if discoveryComplete && !lastTry {
			logger.Info(ctx, "discovery finished, wait %f seconds for device registration",
				c.waitDeviceRegisterTimeout.Seconds())
			lastTry = true
			endTime = time.Now().Add(c.waitDeviceRegisterTimeout)
		}
		if lastTry && time.Now().After(endTime) {
			msg := "registered device not found"
			logger.Error(ctx, "%s", msg)
			return Device{}, errors.New(msg)
		}
		time.Sleep(time.Second)
	}
}

func (c *NVMeConnector) connectMultipathDevice(
	ctx context.Context, _ []gonvme.NVMESession, info NVMeVolumeInfo, useFC bool,
) (Device, error) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.connectMultipathDevice")()
	devCH := make(chan DevicePathResult)
	wg := sync.WaitGroup{}
	discoveryCtx, cFunc := context.WithTimeout(ctx, c.waitDeviceTimeout)
	defer cFunc()

	wg.Add(1)
	go c.discoverDevice(discoveryCtx, &wg, devCH, info, useFC)
	// for non blocking wg wait
	wgCH := make(chan struct{})
	go func() {
		wg.Wait()
		close(wgCH)
	}()

	var devices []string
	var mpath string
	wwn := info.WWN
	var wwnAdded, discoveryComplete, lastTry bool
	var endTime time.Time
	nguid := ""
	for {
		// get discovered devices
		select {
		case <-ctx.Done():
			return Device{}, errors.New("connectMultipathDevice canceled")
		default:
		}
		if nguid == "" {
			devices, nguid = readNVMeDevicesFromResultCH(discoveryCtx, devCH, devices)
		}

		// check all discovery gorutines finished
		if !discoveryComplete {
			select {
			case <-wgCH:
				discoveryComplete = true
				logger.Info(ctx, "all discover goroutines complete")
			default:
				logger.Info(ctx, "discover goroutines are still running")
			}
		}
		if discoveryComplete && len(devices) == 0 {
			msg := "discover complete but devices not found"
			logger.Error(ctx, "%s", msg)
			return Device{}, errors.New(msg)
		}
		if wwn == "" && len(devices) != 0 {
			logger.Info(ctx, "Invalid WWN provided ")
		}

		if wwn != "" && mpath == "" {
			var err error
			mpath, err = c.scsi.GetNVMEDMDeviceByChildren(ctx, devices)
			if err != nil {
				logger.Debug(ctx, "failed to get DM by children: %s", err.Error())
			}
			if mpath == "" && !wwnAdded {
				if err := c.multipath.AddWWID(ctx, wwn); err == nil {
					wwnAdded = true
				} else {
					logger.Info(ctx, "%s", err.Error())
				}
			}
		}
		if mpath != "" {
			// use nguid as wwn for nvme devices
			var err error
			if err = c.scsi.WaitUdevSymlinkNVMe(ctx, mpath, nguid); err == nil {
				logger.Info(ctx, "multipath device found: %s", mpath)
				return Device{WWN: wwn, Name: mpath, MultipathID: wwn}, nil
			}
		}
		if discoveryComplete && !lastTry {
			logger.Info(ctx, "discovery finished, wait %f seconds for DM to appear",
				c.waitDeviceRegisterTimeout.Seconds())
			lastTry = true
			for _, d := range devices {
				if err := c.multipath.AddPath(ctx, path.Join("/dev/", d)); err != nil {
					logger.Error(ctx, "%s", err.Error())
				}
			}
			endTime = time.Now().Add(c.waitDeviceRegisterTimeout)
		}
		if lastTry && time.Now().After(endTime) {
			msg := "registered multipath device not found"
			logger.Error(ctx, "%s", msg)
			return Device{}, errors.New(msg)
		}
		time.Sleep(time.Second)
	}
}

func (c *NVMeConnector) validateNVMeVolumeInfo(ctx context.Context, info *NVMeVolumeInfo) error {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.validateNVMeVolumeInfo")()
	if len(info.Targets) == 0 {
		return errors.New("at least one NVMe target required")
	}
	// Filter out incomplete entries (e.g. SDT portals whose NQN was not discovered
	// due to PowerFlex NVMe zoning or transient unreachability at node startup)
	// rather than hard-erroring on the first incomplete target. Only fail if no
	// usable targets remain after filtering.
	valid := make([]NVMeTargetInfo, 0, len(info.Targets))
	for _, t := range info.Targets {
		if t.Target == "" || t.Portal == "" {
			logger.Info(ctx, "NVMeConnector: skipping target with empty NQN or portal (portal=%q nqn=%q)", t.Portal, t.Target)
			continue
		}
		valid = append(valid, t)
	}
	info.Targets = valid
	if len(info.Targets) == 0 {
		return errors.New("no valid NVMe targets: all entries have empty NQN or portal")
	}

	if info.WWN == "" {
		return errors.New("invalid volume wwn")
	}

	return nil
}

func (c *NVMeConnector) discoverDevice(ctx context.Context, wg *sync.WaitGroup, result chan DevicePathResult, info NVMeVolumeInfo, useFC bool) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.discoverDevice")()
	defer wg.Done()
	wwn := info.WWN

	var devicePathResult DevicePathResult
	retryCount := 0
	for {
		nguidResult := ""

		DevicePathsAndNamespaces, err := c.nvmeLib.ListNVMeDeviceAndNamespace()
		if err != nil {
			logger.Error(ctx, "Couldn't find the nvme namespaces %s", err.Error())
		}
		var devicePaths []string
		var devicePath string
		var namespace string
		logger.Debug(ctx, "DevicePathsAndNamespaces %+v retryCount %d", DevicePathsAndNamespaces, retryCount)
		for _, DevicePathAndNamespace := range DevicePathsAndNamespaces {
			devicePath = DevicePathAndNamespace.DevicePath
			namespace = DevicePathAndNamespace.Namespace
			nguid, newnamespace, _ := c.nvmeLib.GetNVMeDeviceData(devicePath)
			logger.Debug(ctx, "nguid %s, wwn %s, newnamespace %s, namespace %s", nguid, wwn, newnamespace, namespace)
			if c.wwnMatches(nguid, wwn) && namespace == newnamespace {
				devicePaths = append(devicePaths, devicePath)
				nguidResult = nguid
				// using two nvme devices for each volume for the multipath discovery
				if len(devicePaths) >= 2 {
					break
				}
			}
		}
		devicePathResult = DevicePathResult{devicePaths: devicePaths, nguid: nguidResult}
		logger.Debug(ctx, "devicePathResult: %v nguidResult: %v retryCount: %v", devicePathResult, nguidResult, retryCount)
		if nguidResult != "" || retryCount == 1 {
			break
		}
		err = c.tryNVMeConnect(ctx, info, useFC)
		if err != nil {
			logger.Error(ctx, "Couldn't perform duplicate NVMe connect")
		}
		retryCount = retryCount + 1
	}

	result <- devicePathResult
}

// wwnMatches checks if the given nguid and wwn match.
//
// Parameters:
// - nguid: a string representing the nguid.
// - wwn: a string representing the wwn.
//
// Returns:
// - a boolean indicating whether the wwn matches the nguid.
func (c *NVMeConnector) wwnMatches(nguid, wwn string) bool {
	/*
			// PowerStore
			Sample wwn : naa.68ccf098001111a2222b3d4444a1b23c
			token1: 1111a2222b3d4444
			token2: a1b23c
			Sample nguid : 1111a2222b3d44448ccf096800a1b23c

			// PowerMax
			nguid: 12635330303134340000976000012000
			wwn:   60000970000120001263533030313434
		           11aaa111111111a11a111a1111aa1111
		           1a111a1111aa1111 1aaa11 1 1111111a1
			nguid: wwn[last16] 		+ wwn[1:6] 	+ wwn[0] + wwn[7:15]
				   1263533030313434 + 000097 	+ 6		 + 000012000
	*/
	if len(wwn) < 32 {
		return false
	}

	wwn = strings.ToLower(wwn)
	wwn = strings.TrimPrefix(wwn, "naa.")

	var token1, token2 string
	if strings.HasPrefix(wwn, PowerStoreOUIPrefix) {
		token1 = wwn[13 : len(wwn)-7]
		token2 = wwn[len(wwn)-6 : len(wwn)-1]
		csmlog.Debugf("PowerStore: %s %s %s %t", token1, token2, nguid, strings.Contains(nguid, token2))
		if strings.Contains(nguid, token1) && strings.Contains(nguid, token2) {
			return true
		}
	} else if strings.HasPrefix(wwn, PowerMaxOUIPrefix) {
		token1 = wwn[16:]
		token2 = wwn[1:7]
		csmlog.Debugf("Powermax: %s %s %s %t", token1, token2, nguid, strings.HasPrefix(nguid, token1+token2))
		if strings.HasPrefix(nguid, token1+token2) {
			return true
		}
	} else {
		return strings.EqualFold(nguid, wwn)
	}

	return false
}

func (c *NVMeConnector) tryNVMeConnect(ctx context.Context, info NVMeVolumeInfo, useFC bool) error {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.tryNVMeConnect")()
	targets := info.Targets

	if useFC {
		FCHostsInfo, err := c.getFCHostInfo(ctx)
		if err != nil {
			logger.Error(ctx, "Error gathering NVMe/FC Hosts on the host side: %v", err)
			return err
		}

		for _, t := range targets {
			for _, FCHostInfo := range FCHostsInfo {
				hostAddress := strings.Replace(fmt.Sprintf("nn-%s:pn-%s", FCHostInfo.NodeName, FCHostInfo.PortName), "\n", "", -1)
				tgt := gonvme.NVMeTarget{Portal: t.Portal, TargetNqn: t.Target, HostAdr: hostAddress}
				err = c.nvmeLib.NVMeFCConnect(tgt, true)
				if err != nil {
					logger.Error(ctx, "Couldn't connect to NVMeFC target")
					continue
				}
				return nil
			}
		}
	}
	return nil
}

func readNVMeDevicesFromResultCH(ctx context.Context, ch chan DevicePathResult, _ []string) ([]string, string) {
	var devicePathResult DevicePathResult
	var devicePaths []string
	select {
	case devicePathResult = <-ch:
	case <-ctx.Done():
		return devicePaths, ""
	}
	for _, dpath := range devicePathResult.devicePaths {
		// modify dpath /dev/nvme0n1 -> nvme0n1
		newpath := strings.ReplaceAll(dpath, "/dev/", "")
		devicePaths = append(devicePaths, newpath)
	}
	return devicePaths, devicePathResult.nguid
}

func (c *NVMeConnector) checkNVMeSessions(
	ctx context.Context, info NVMeVolumeInfo,
) ([]gonvme.NVMESession, error) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.checkNVMeSessions")()
	var activeSessions []gonvme.NVMESession
	// var targetsToLogin []NVMeTargetInfo
	for _, t := range info.Targets {
		logger.Info(ctx,
			"check NVMe session for %s %s", t.Portal, t.Target)

		session, _, err := c.getSessionByTargetInfo(ctx, t)
		if err != nil {
			logger.Error(ctx,
				"unable to get nvme session info: %s", err.Error())
			continue
		}
		activeSessions = append(activeSessions, session)
	}

	errMsg := "can't find active nvme session"

	if len(activeSessions) == 0 {
		logger.Error(ctx, "%s", errMsg)
		return nil, errors.New(errMsg)
	}
	logger.Info(ctx, "found active nvme sessions")
	return activeSessions, nil
}

func (c *NVMeConnector) getSessionByTargetInfo(ctx context.Context,
	target NVMeTargetInfo,
) (gonvme.NVMESession, bool, error) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.getSessionByTargetInfo")()
	r := gonvme.NVMESession{}
	logPrefix := fmt.Sprintf("Portal: %s, Target: %s :", target.Portal, target.Target)
	sessions, err := c.nvmeLib.GetSessions()
	if err != nil {
		logger.Error(ctx, logPrefix+"unable to get nvme sessions: %s", err.Error())
		return r, false, err
	}
	var found bool
	// TODO: check if comparision needs contains check
	for _, s := range sessions {
		if s.Target == target.Target && s.Portal == target.Portal {
			r = s
			found = true
			break
		}
	}
	if found {
		logger.Info(ctx, "%s", logPrefix+"nvme session found")
	} else {
		logger.Info(ctx, "%s", logPrefix+"nvme session not found")
	}
	return r, found, nil
}

func (c *NVMeConnector) getFCHostInfo(ctx context.Context) ([]FCHBAInfo, error) {
	defer tracer.TraceFuncCall(ctx, "NVMeConnector.getFCHostInfo")()
	logger.Info(ctx, "get FC hbas info")
	match, err := c.filePath.Glob("/sys/class/fc_host/host*")
	if err != nil {
		logger.Error(ctx, "%s", err.Error())
		return nil, err
	}

	var FCHostsInfo []FCHBAInfo
	for _, m := range match {
		var FCHostInfo FCHBAInfo
		data, err := c.os.ReadFile(path.Join(m, "port_name"))
		if err != nil {
			logger.Error(ctx, "match: %s failed to read port_name file: %s", match, err.Error())
			continue
		}
		FCHostInfo.PortName = strings.TrimSpace(string(data))

		data, err = c.os.ReadFile(path.Join(m, "node_name"))
		if err != nil {
			logger.Error(ctx, "match: %s failed to read node_name file: %s", match, err.Error())
			continue
		}
		FCHostInfo.NodeName = strings.TrimSpace(string(data))
		FCHostsInfo = append(FCHostsInfo, FCHostInfo)
	}
	logger.Info(ctx, "FC has been found: %s", FCHostsInfo)
	return FCHostsInfo, nil
}
