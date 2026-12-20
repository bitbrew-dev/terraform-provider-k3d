package kube

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/client-go/tools/clientcmd"
)

var (
	errEmptyKubeconfig = errors.New("kubeconfig is empty")

	// errParseKubeconfig leaves out the parser's message, which can quote the
	// kubeconfig's contents.
	errParseKubeconfig = errors.New("parse kubeconfig: it must be the contents of a kubeconfig file, not its path")
)

// Context describes the current context of a kubeconfig.
type Context struct {
	Name        string
	ClusterName string
	UserName    string
	Namespace   string
	Host        string
}

// CurrentContext reads the current context from a kubeconfig's contents. It
// needs no cluster connection.
func CurrentContext(kubeconfig string) (Context, error) {
	if strings.TrimSpace(kubeconfig) == "" {
		return Context{}, errEmptyKubeconfig
	}
	raw, err := clientcmd.Load([]byte(kubeconfig))
	if err != nil {
		return Context{}, errParseKubeconfig
	}
	current, ok := raw.Contexts[raw.CurrentContext]
	if !ok {
		return Context{}, fmt.Errorf("kubeconfig has no context %q", raw.CurrentContext)
	}
	cluster, ok := raw.Clusters[current.Cluster]
	if !ok {
		return Context{}, fmt.Errorf("kubeconfig has no cluster %q", current.Cluster)
	}
	return Context{
		Name:        raw.CurrentContext,
		ClusterName: current.Cluster,
		UserName:    current.AuthInfo,
		Namespace:   current.Namespace,
		Host:        cluster.Server,
	}, nil
}
