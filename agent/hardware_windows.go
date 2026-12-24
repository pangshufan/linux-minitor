package main

import (
	"encoding/binary"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getFirmwareTable = kernel32.NewProc("GetSystemFirmwareTable")
var getFirmwareType = kernel32.NewProc("GetFirmwareType")
var createDXGIFactory = windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")

type dxgiDesc struct {
	Description                                                     [128]uint16
	VendorID, DeviceID, SubSystemID, Revision                       uint32
	DedicatedVideoMemory, DedicatedSystemMemory, SharedSystemMemory uintptr
	LUID                                                            windows.LUID
	Flags                                                           uint32
}

type comObject struct{ vtable *[13]uintptr }

func comMethod(object *comObject, index int, args ...uintptr) uintptr {
	result, _, _ := syscall.SyscallN(object.vtable[index], append([]uintptr{uintptr(unsafe.Pointer(object))}, args...)...)
	return result
}
func gpuAdapterKey(high, low uint32) string { return fmt.Sprintf("gpu/windows/%08x-%08x", high, low) }
func windowsGPUInventory() ([]map[string]any, error) {
	if err := createDXGIFactory.Find(); err != nil {
		return nil, err
	}
	iid := windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	var factory *comObject
	status, _, _ := createDXGIFactory.Call(uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&factory)))
	if int32(status) < 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1 HRESULT 0x%08x", uint32(status))
	}
	defer comMethod(factory, 2)
	result := []map[string]any{}
	for i := 0; i < 256; i++ {
		var adapter *comObject
		status := comMethod(factory, 12, uintptr(i), uintptr(unsafe.Pointer(&adapter)))
		if uint32(status) == 0x887a0002 {
			return result, nil
		}
		if int32(status) < 0 {
			return nil, fmt.Errorf("EnumAdapters1 HRESULT 0x%08x", uint32(status))
		}
		var desc dxgiDesc
		status = comMethod(adapter, 10, uintptr(unsafe.Pointer(&desc)))
		comMethod(adapter, 2)
		if int32(status) < 0 {
			return nil, fmt.Errorf("GetDesc1 HRESULT 0x%08x", uint32(status))
		}
		if desc.Flags&2 != 0 {
			continue
		} // Software rasterizer, not a hardware GPU.
		result = append(result, map[string]any{"key": gpuAdapterKey(uint32(desc.LUID.HighPart), desc.LUID.LowPart), "name": windows.UTF16ToString(desc.Description[:]), "vendor_id": fmt.Sprintf("%04x", desc.VendorID), "device_id": fmt.Sprintf("%04x", desc.DeviceID), "subsystem_id": fmt.Sprintf("%08x", desc.SubSystemID), "dedicated_video_memory_bytes": uint64(desc.DedicatedVideoMemory), "dedicated_system_memory_bytes": uint64(desc.DedicatedSystemMemory), "shared_system_memory_limit_bytes": uint64(desc.SharedSystemMemory), "source": "DXGI"})
	}
	return nil, fmt.Errorf("adapter enumeration exceeded 256 devices")
}
func windowsPCIInventory() ([]map[string]any, error) {
	set, err := windows.SetupDiGetClassDevsEx(nil, "PCI", 0, windows.DIGCF_PRESENT|windows.DIGCF_ALLCLASSES, 0, "")
	if err != nil {
		return nil, err
	}
	defer set.Close()
	result := []map[string]any{}
	for i := 0; i < 4096; i++ {
		dev, err := set.EnumDeviceInfo(i)
		if err == windows.ERROR_NO_MORE_ITEMS {
			return result, nil
		}
		if err != nil {
			return nil, err
		}
		id, err := set.DeviceInstanceID(dev)
		if err != nil {
			return nil, err
		}
		entry := map[string]any{"instance_id": id}
		for key, property := range map[string]windows.SPDRP{"description": windows.SPDRP_DEVICEDESC, "hardware_ids": windows.SPDRP_HARDWAREID, "location": windows.SPDRP_LOCATION_INFORMATION, "location_paths": windows.SPDRP_LOCATION_PATHS, "bus": windows.SPDRP_BUSNUMBER, "address": windows.SPDRP_ADDRESS} {
			if value, err := set.DeviceRegistryProperty(dev, property); err == nil {
				entry[key] = value
			}
		}
		pciGUID := windows.GUID{Data1: 0x3ab22e31, Data2: 0x8264, Data3: 0x4b4e, Data4: [8]byte{0x9a, 0xf5, 0xa8, 0xd2, 0xd8, 0xe3, 0x3e, 0x62}}
		driverGUID := windows.GUID{Data1: 0xa8b865dd, Data2: 0x2e3d, Data3: 0x4094, Data4: [8]byte{0xad, 0x97, 0xe5, 0x93, 0xa7, 0x0c, 0x75, 0xd6}}
		for key, pid := range map[string]uint32{"pcie_current_speed_code": 9, "pcie_current_width": 10, "pcie_max_speed_code": 11, "pcie_max_width": 12} {
			property := windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID(pciGUID), PID: windows.DEVPROPID(pid)}
			if value, err := pciUintProperty(set, dev, property); err == nil {
				entry[key] = value
			}
		}
		for key, pid := range map[string]uint32{"driver_version": 3, "driver_provider": 9} {
			property := windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID(driverGUID), PID: windows.DEVPROPID(pid)}
			if value, err := windows.SetupDiGetDeviceProperty(set, dev, &property); err == nil {
				entry[key] = value
			}
		}
		result = append(result, entry)
	}
	return nil, fmt.Errorf("PCI enumeration exceeded 4096 devices")
}
func windowsHardwareInventory(s *inventorySnapshot) {
	// Numeric RSMB provider signature as specified by GetSystemFirmwareTable.
	n, _, err := getFirmwareTable.Call(0x52534d42, 0, 0, 0)
	if n < 8 || n > 16*1024*1024 {
		s.Issues["hardware/smbios"] = fmt.Sprintf("firmware table unavailable: %v", err)
	} else {
		data := make([]byte, n)
		got, _, err := getFirmwareTable.Call(0x52534d42, 0, uintptr(unsafe.Pointer(&data[0])), n)
		if got != n || uint64(binary.LittleEndian.Uint32(data[4:8])) > uint64(n-8) {
			s.Issues["hardware/smbios"] = fmt.Sprintf("invalid firmware table: %v", err)
		} else if hardware, err := parseSMBIOS(data[8 : 8+binary.LittleEndian.Uint32(data[4:8])]); err != nil {
			s.Issues["hardware/smbios"] = err.Error()
		} else {
			oldCPU, _ := s.Hardware["cpu"].(map[string]any)
			for k, v := range hardware {
				s.Hardware[k] = v
			}
			cpu := s.Hardware["cpu"].(map[string]any)
			for k, v := range oldCPU {
				cpu[k] = v
			}
		}
	}
	var firmware uint32
	ok, _, err := getFirmwareType.Call(uintptr(unsafe.Pointer(&firmware)))
	if ok == 0 {
		s.Issues["hardware/firmware"] = fmt.Sprint(err)
	} else {
		s.System["firmware_mode"] = map[uint32]string{1: "BIOS", 2: "UEFI"}[firmware]
	}
	if adapters, err := windowsGPUInventory(); err != nil {
		s.Issues["hardware/gpu"] = err.Error()
	} else {
		s.Hardware["gpus"] = adapters
	}
	if devices, err := windowsPCIInventory(); err != nil {
		s.Issues["hardware/pci"] = err.Error()
	} else {
		s.Hardware["pci_devices"] = devices
		// Match complete VEN/DEV/SUBSYS tuples. Keep all matching PCI locations:
		// identical cards cannot be associated with a DXGI LUID by their model alone.
		if gpus, ok := s.Hardware["gpus"].([]map[string]any); ok {
			for _, gpu := range gpus {
				matches := []map[string]any{}
				token := strings.ToUpper(fmt.Sprintf("VEN_%s&DEV_%s&SUBSYS_%s", gpu["vendor_id"], gpu["device_id"], gpu["subsystem_id"]))
				for _, device := range devices {
					if strings.Contains(strings.ToUpper(device["instance_id"].(string)), token) {
						matches = append(matches, device)
					}
				}
				gpu["pci_candidates"] = matches
			}
		}
	}
}

var setupDeviceProperty = windows.NewLazySystemDLL("setupapi.dll").NewProc("SetupDiGetDevicePropertyW")

func pciUintProperty(set windows.DevInfo, dev *windows.DevInfoData, key windows.DEVPROPKEY) (uint32, error) {
	var kind windows.DEVPROPTYPE
	var value, required uint32
	ok, _, err := setupDeviceProperty.Call(uintptr(set), uintptr(unsafe.Pointer(dev)), uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&kind)), uintptr(unsafe.Pointer(&value)), 4, uintptr(unsafe.Pointer(&required)), 0)
	if ok == 0 {
		return 0, err
	}
	if kind != windows.DEVPROP_TYPE_UINT32 || required != 4 {
		return 0, fmt.Errorf("unexpected PCI property type")
	}
	return value, nil
}
