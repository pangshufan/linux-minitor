package main

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

// SMBIOS strings and record lengths are firmware-controlled: never trust offsets.
func parseSMBIOS(table []byte) (map[string]any, error) {
	dmi := map[string]string{}
	devices := []map[string]any{}
	slots := []map[string]any{}
	arrays := []map[string]any{}
	cpu := map[string]any{}
	packages, cores := 0, 0
	for offset := 0; offset < len(table); {
		if len(table)-offset < 4 {
			return nil, fmt.Errorf("truncated SMBIOS header")
		}
		length := int(table[offset+1])
		if length < 4 || length > len(table)-offset {
			return nil, fmt.Errorf("invalid SMBIOS record length")
		}
		record := table[offset : offset+length]
		end := offset + length
		for end+1 < len(table) && (table[end] != 0 || table[end+1] != 0) {
			end++
		}
		if end+1 >= len(table) {
			return nil, fmt.Errorf("unterminated SMBIOS string set")
		}
		texts := strings.Split(string(table[offset+length:end]), "\x00")
		text := func(at int) string {
			if at >= len(record) || record[at] == 0 || int(record[at]) > len(texts) {
				return ""
			}
			return strings.TrimSpace(texts[int(record[at])-1])
		}
		put := func(key string, at int) {
			if value := text(at); value != "" {
				dmi[key] = value
			}
		}
		u16 := func(at int) uint16 {
			if at+2 > len(record) {
				return 0
			}
			return binary.LittleEndian.Uint16(record[at:])
		}
		u32 := func(at int) uint32 {
			if at+4 > len(record) {
				return 0
			}
			return binary.LittleEndian.Uint32(record[at:])
		}
		switch record[0] {
		case 0:
			put("bios_vendor", 4)
			put("bios_version", 5)
			put("bios_date", 8)
		case 1:
			put("sys_vendor", 4)
			put("product_name", 5)
			put("product_version", 6)
			put("product_serial", 7)
		case 2:
			put("board_vendor", 4)
			put("board_name", 5)
			put("board_version", 6)
			put("board_serial", 7)
		case 4:
			if len(record) > 35 && record[24]&0x40 != 0 {
				packages++
				count := int(record[35])
				if count == 255 {
					count = int(u16(42))
				}
				cores += count
			}
		case 9:
			if len(record) < 8 {
				break
			}
			entry := map[string]any{"designation": text(4), "type_code": int(record[5])}
			if len(record) > 7 {
				entry["usage_code"] = int(record[7])
			}
			if len(record) >= 17 {
				entry["segment"] = u16(13)
				entry["bus"] = record[15]
				entry["device"] = record[16] >> 3
				entry["function"] = record[16] & 7
			}
			slots = append(slots, entry)
		case 16:
			if len(record) >= 15 && record[5] == 3 {
				arrays = append(arrays, map[string]any{"handle": u16(2), "slots": u16(13), "error_correction_code": record[6]})
			}
		case 17:
			if len(record) < 21 {
				break
			}
			entry := map[string]any{"locator": text(16), "bank": text(17), "array_handle": u16(4), "manufacturer": text(23), "serial": text(24), "part_number": text(26)}
			types := map[byte]string{18: "DDR", 19: "DDR2", 24: "DDR3", 26: "DDR4", 27: "LPDDR", 28: "LPDDR2", 29: "LPDDR3", 30: "LPDDR4", 34: "DDR5", 35: "LPDDR5"}
			entry["type"] = types[record[18]]
			entry["type_code"] = record[18]
			size := u16(12)
			switch {
			case size == 0:
				entry["populated"] = false
				entry["size"] = "未安装"
				entry["size_bytes"] = uint64(0)
			case size == 0xffff:
				entry["populated"] = true
				entry["size"] = "未知"
			default:
				entry["populated"] = true
				var n uint64
				if size == 0x7fff {
					if len(record) >= 32 {
						n = uint64(u32(28)&0x7fffffff) * 1024 * 1024
					}
				} else if size&0x8000 != 0 {
					n = uint64(size&0x7fff) * 1024
				} else {
					n = uint64(size) * 1024 * 1024
				}
				if n > 0 {
					entry["size_bytes"] = n
					entry["size"] = strconv.FormatUint(n/(1024*1024), 10) + " MiB"
				}
			}
			speed := uint32(u16(32))
			if speed == 0 {
				speed = uint32(u16(21))
			}
			if speed == 65535 {
				speed = u32(88)
				if speed == 0 {
					speed = u32(84)
				}
			}
			if speed > 0 {
				entry["configured_speed_mts"] = speed
				entry["speed"] = fmt.Sprintf("%d MT/s", speed)
			}
			devices = append(devices, entry)
		case 127:
			return smbiosResult(dmi, devices, slots, arrays, cpu, packages, cores), nil
		}
		offset = end + 2
	}
	return smbiosResult(dmi, devices, slots, arrays, cpu, packages, cores), nil
}
func smbiosResult(dmi map[string]string, devices, slots, arrays []map[string]any, cpu map[string]any, packages, cores int) map[string]any {
	if packages > 0 {
		cpu["packages_visible"] = packages
	}
	if cores > 0 {
		cpu["cores_visible"] = cores
	}
	count := 0
	for _, a := range arrays {
		count += int(a["slots"].(uint16))
	}
	out := map[string]any{"dmi": dmi, "memory_devices": devices, "memory_arrays": arrays, "system_slots": slots, "cpu": cpu, "hardware_source": "SMBIOS"}
	if count > 0 {
		out["memory_slots_total"] = count
	}
	return out
}
