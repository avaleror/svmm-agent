package commands

import "github.com/virtmm/svmm-proto/events"

// supported lists the command types Handle carries out. The registration sends it, so the server
// can tell what this agent does without guessing from its version. Keep it in step with the
// switch in Handle: TestSupportedMatchesHandle fails when a type in the list is not handled.
var supported = []string{
	events.TypePing, events.TypeStartVM, events.TypeStopVM, events.TypeRebootVM,
	events.TypePauseVM, events.TypeResumeVM, events.TypeOpenConsole, events.TypeDefineVM,
	events.TypeCreateVM, events.TypeCloneVM, events.TypeListVolumes, events.TypeDeleteVolume,
	events.TypeChangeMedia, events.TypeDeleteVM, events.TypeCreateNetwork, events.TypeNetworkAction,
	events.TypeCreatePool, events.TypePoolAction, events.TypeChangeInterface, events.TypeChangeDisk,
	events.TypeChangeFilesystem, events.TypeChangeVolume, events.TypeSetAutostart,
	events.TypeChangeVMSettings, events.TypeUndefineVM, events.TypeCreateSnapshot,
	events.TypeRevertSnapshot, events.TypeDeleteSnapshot, events.TypeFullRefresh,
}

// Supported returns the event types of the commands this agent carries out.
func Supported() []string { return append([]string(nil), supported...) }
