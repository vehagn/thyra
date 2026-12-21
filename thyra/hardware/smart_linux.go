//go:build linux

package hardware

import (
	"slices"

	smart "github.com/anatol/smart.go"
	"github.com/dustin/go-humanize"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

// readSMART reads a disk's health as Talos's SMART probe does (the same library), plus
// what nvme smart-log shows for NVMe drives. It only reads: no self-test, and a
// spun-down hard disk is left asleep.
func readSMART(devPath string, rotational bool) *SMART {
	dev, err := smart.Open(devPath)
	if err != nil {
		return &SMART{Error: err.Error()}
	}
	defer dev.Close() //nolint:errcheck

	s := &SMART{SMARTStatusSpec: block.SMARTStatusSpec{DevPath: devPath, DevType: dev.Type(), Healthy: true}}

	switch d := dev.(type) {
	case *smart.NVMeDevice:
		readNVMe(s, d)
	case *smart.SataDevice:
		if rotational {
			if mode, err := d.CheckPowerMode(); err == nil && (mode == smart.AtaPowerModeStandby || mode == smart.AtaPowerModeStandbyY) {
				s.PowerState = "standby"
				s.Message = "asleep: not woken to read SMART"

				return s
			}
		}

		readSATA(s, d)
	default:
		readGeneric(s, dev)
	}

	return s
}

func readGeneric(s *SMART, dev smart.Device) {
	attrs, err := dev.ReadGenericAttributes()
	if err != nil {
		return
	}

	s.Temperature = uint32(attrs.Temperature)
	s.PowerOnHours = attrs.PowerOnHours
	s.PowerCycles = attrs.PowerCycles
}

func readNVMe(s *SMART, d *smart.NVMeDevice) {
	log, err := d.ReadSMART()
	if err != nil {
		s.Error = err.Error()

		return
	}

	s.CriticalWarning = uint32(log.CritWarning)
	s.Healthy = log.CritWarning == 0
	s.AvailableSpare = uint32(log.AvailSpare)
	s.PercentUsed = uint32(log.PercentUsed)
	s.PowerOnHours = log.PowerOnHours.Val[0]
	s.PowerCycles = log.PowerCycles.Val[0]
	s.MediaErrors = log.MediaErrors.Val[0]
	s.UnsafeShutdowns = log.UnsafeShutdowns.Val[0]
	s.ErrorLogEntries = log.NumErrLogEntries.Val[0]
	s.WarningTempMinutes = log.WarningTempTime
	s.CriticalTempMinutes = log.CritCompTime
	// Data units are thousands of 512-byte blocks.
	s.DataRead = humanize.Bytes(log.DataUnitsRead.Val[0] * 512000)
	s.DataWritten = humanize.Bytes(log.DataUnitsWritten.Val[0] * 512000)

	if log.Temperature >= 273 {
		s.Temperature = uint32(log.Temperature) - 273 // Kelvin
	}

	for _, t := range log.TempSensor {
		if t >= 273 {
			s.Sensors = append(s.Sensors, uint32(t)-273)
		}
	}

	if ctrl, _, err := d.Identify(); err == nil {
		if ctrl.Wctemp >= 273 {
			s.WarningTemperature = uint32(ctrl.Wctemp) - 273
		}

		if ctrl.Cctemp >= 273 {
			s.CriticalTemperature = uint32(ctrl.Cctemp) - 273
		}
	}
}

func readSATA(s *SMART, d *smart.SataDevice) {
	page, err := d.ReadSMARTData()
	if err != nil {
		s.Error = err.Error()

		return
	}

	thresholds, _ := d.ReadSMARTThresholds() //nolint:errcheck

	for id, attr := range page.Attrs {
		a := block.SMARTAttribute{
			ID:       uint32(attr.Id),
			Name:     attr.Name,
			Current:  uint32(attr.Current),
			Worst:    uint32(attr.Worst),
			RawValue: attr.ValueRaw,
		}

		if thresholds != nil {
			if th, ok := thresholds.Thresholds[id]; ok {
				a.Threshold = uint32(th)

				if th > 0 && attr.Current <= th {
					a.Failing = true

					if attr.Flags&smart.AtaAttributeFlagPrefailure != 0 {
						s.Healthy = false
					}
				}
			}
		}

		s.Attributes = append(s.Attributes, a)
	}

	slices.SortFunc(s.Attributes, func(a, b block.SMARTAttribute) int { return int(a.ID) - int(b.ID) })

	readGeneric(s, d)
}
