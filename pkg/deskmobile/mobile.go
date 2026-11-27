package desk

import core "github.com/milind-soni/openmausbot-go/pkg/desk"

func StartDesk(bind string, port int, mode string, dataDir string, envPath string) (string, error) {
	return core.StartDesk(bind, port, mode, dataDir, envPath)
}

func StopDesk() error {
	return core.StopDesk()
}

func IsRunning() bool {
	return core.IsRunning()
}

func GetStateJSON() string {
	return core.GetStateJSON()
}

func TriggerEmergencyStop() error {
	return core.TriggerEmergencyStop()
}

func ResumeTrading() error {
	return core.ResumeTrading()
}
