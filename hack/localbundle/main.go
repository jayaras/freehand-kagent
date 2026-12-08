// Command localbundle writes a kagent bootstrap bundle into a data directory and prints the
// KAGENT_BOOTSTRAP_JSON descriptor that verifies it, so the image can start without a controller.
//
//	go run ./hack/localbundle -data ./tmp/data -config config.json -card card.json
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"google.golang.org/protobuf/proto"

	contract "github.com/kagent-dev/kagent/go/api/bootstrap"
)

func main() {
	data := flag.String("data", "", "directory mounted at /data")
	configPath := flag.String("config", "", "ADKConfig JSON file")
	cardPath := flag.String("card", "", "A2A agent card JSON file")
	controlPlane := flag.String("control-plane", "http://kagent-controller.kagent:8083", "control-plane URL for the descriptor")
	flag.Parse()
	if err := run(*data, *configPath, *cardPath, *controlPlane); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(data, configPath, cardPath, controlPlane string) error {
	config, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	card, err := os.ReadFile(cardPath)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(append(append([]byte(nil), config...), card...))
	revision := hex.EncodeToString(sum[:])
	bundle, err := contract.NewBundle(revision, config, card)
	if err != nil {
		return err
	}
	raw, err := proto.Marshal(bundle)
	if err != nil {
		return err
	}
	// contract.Directory is /data/kagent/bootstrap inside the container.
	directory := filepath.Join(data, "kagent", "bootstrap")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(directory, "bundle.pb"), raw, 0o644); err != nil {
		return err
	}
	descriptor, err := json.Marshal(contract.Descriptor{
		FormatVersion: contract.FormatVersion, ControlPlaneURL: controlPlane, Revision: revision, SHA256: bundle.Sha256,
	})
	if err != nil {
		return err
	}
	fmt.Println(string(descriptor))
	return nil
}
