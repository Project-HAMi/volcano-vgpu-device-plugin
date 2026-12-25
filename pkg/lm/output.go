/**
# Copyright 2024 NVIDIA CORPORATION
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
**/

package lm

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	nfdv1alpha1 "sigs.k8s.io/node-feature-discovery/api/nfd/v1alpha1"

	"github.com/google/renameio"

	spec "volcano.sh/k8s-device-plugin/api/config/v1"
	"volcano.sh/k8s-device-plugin/pkg/flags"
)

// Outputer defines a mechanism to output labels.
type Outputer interface {
	Output(context.Context, Labels) error
}

// NewOutputer creates a new Outputer for the specified configuration.
func NewOutputer(ctx context.Context, config *spec.Config, nodeConfig flags.NodeConfig, clientSets flags.ClientSets) (Outputer, error) {
	if config.Flags.UseNodeFeatureAPI == nil || !*config.Flags.UseNodeFeatureAPI {
		return ToFile(*config.Flags.GFD.OutputFile), nil
	}

	if nodeConfig.Name == "" {
		return nil, fmt.Errorf("required flag node-name not set")
	}
	if nodeConfig.Namespace == "" {
		return nil, fmt.Errorf("required flag namespace not set")
	}

	if ctx == nil {
		ctx = context.Background()
	}
	ownerRefs, err := getOwnerReferences(ctx, clientSets.Core, nodeConfig.Namespace, nodeConfig.PodName)
	if err != nil {
		// Log the error but continue without owner references.
		klog.Warningf("Failed to resolve owner references: %v", err)
	}

	o := nodeFeatureObject{
		nodeConfig:   nodeConfig,
		nfdClientset: clientSets.NFD,
		ownerRefs:    ownerRefs,
	}
	return &o, nil
}

// ToFile creates an Outputer that writes labels to the specified file path.
func ToFile(path string) Outputer {
	if path == "" {
		return &toWriter{os.Stdout}
	}

	o := toFile(path)
	return &o
}

// toFile writes to the specified file.
type toFile string

// toWriter writes to the specified writer
type toWriter struct {
	io.Writer
}

// Output writes labels atomically to the file path using renameio.
func (path *toFile) Output(ctx context.Context, labels Labels) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	klog.Infof("Writing labels to output file %v", *path)

	buffer := new(bytes.Buffer)
	output := &toWriter{buffer}
	if err := output.Output(ctx, labels); err != nil {
		return fmt.Errorf("error writing labels to buffer: %v", err)
	}
	// write file atomically
	if err := renameio.WriteFile(string(*path), buffer.Bytes(), 0644); err != nil {
		return fmt.Errorf("error atomically writing file '%s': %w", *path, err)
	}
	return nil
}

// Output writes formatted key=value labels to the destination writer.
func (output *toWriter) Output(ctx context.Context, labels Labels) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for k, v := range labels {
		_, err := fmt.Fprintf(output, "%s=%s\n", k, v)
		if err != nil {
			return err
		}
	}
	return nil
}

const nodeFeatureVendorPrefix = "nvidia-features-for"

var nodeFeatureResource = nfdv1alpha1.SchemeGroupVersion.WithResource("nodefeatures")

func toUnstructured(nfr *nfdv1alpha1.NodeFeature) (*unstructured.Unstructured, error) {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(nfr)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: obj}
	u.SetGroupVersionKind(nfdv1alpha1.SchemeGroupVersion.WithKind("NodeFeature"))
	return u, nil
}

type nodeFeatureObject struct {
	nodeConfig   flags.NodeConfig
	nfdClientset dynamic.Interface
	ownerRefs    []metav1.OwnerReference
}

// Output creates/updates the node-specific NodeFeature custom resource.
func (n *nodeFeatureObject) Output(ctx context.Context, labels Labels) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nodename := n.nodeConfig.Name
	if nodename == "" {
		return fmt.Errorf("required flag %q not set", "node-name")
	}
	namespace := n.nodeConfig.Namespace
	nodeFeatureName := strings.Join([]string{nodeFeatureVendorPrefix, nodename}, "-")

	nodeFeatures := n.nfdClientset.Resource(nodeFeatureResource).Namespace(namespace)
	current, err := nodeFeatures.Get(ctx, nodeFeatureName, metav1.GetOptions{})
	if err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("failed to get NodeFeature object: %w", err)
	}

	if errors.IsNotFound(err) {
		klog.Infof("creating NodeFeature object %s", nodeFeatureName)
		nfr := &nfdv1alpha1.NodeFeature{
			ObjectMeta: metav1.ObjectMeta{
				Name:            nodeFeatureName,
				Labels:          map[string]string{nfdv1alpha1.NodeFeatureObjNodeNameLabel: nodename},
				OwnerReferences: n.ownerRefs,
			},
			Spec: nfdv1alpha1.NodeFeatureSpec{Features: *nfdv1alpha1.NewFeatures(), Labels: labels},
		}
		obj, err := toUnstructured(nfr)
		if err != nil {
			return fmt.Errorf("failed to encode NodeFeature object %q: %w", nfr.Name, err)
		}
		nfrCreated, err := nodeFeatures.Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create NodeFeature object %q: %w", nfr.Name, err)
		}
		klog.Infof("created NodeFeature object %v", nfrCreated)
		return nil
	}

	nfr := &nfdv1alpha1.NodeFeature{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(current.Object, nfr); err != nil {
		return fmt.Errorf("failed to decode NodeFeature object %q: %w", nodeFeatureName, err)
	}
	nfrUpdated := nfr.DeepCopy()
	nfrUpdated.Labels = map[string]string{nfdv1alpha1.NodeFeatureObjNodeNameLabel: nodename}
	nfrUpdated.Spec = nfdv1alpha1.NodeFeatureSpec{Features: *nfdv1alpha1.NewFeatures(), Labels: labels}
	nfrUpdated.OwnerReferences = n.ownerRefs

	if apiequality.Semantic.DeepEqual(nfr, nfrUpdated) {
		klog.Infof("no changes in NodeFeature object %s", nodeFeatureName)
		return nil
	}

	klog.Infof("Updating NodeFeature object %s", nodeFeatureName)
	obj, err := toUnstructured(nfrUpdated)
	if err != nil {
		return fmt.Errorf("failed to encode NodeFeature object %q: %w", nfr.Name, err)
	}
	updated, err := nodeFeatures.Update(ctx, obj, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update NodeFeature object %q: %w", nfr.Name, err)
	}
	klog.Infof("NodeFeature object updated: %v", updated)
	return nil
}

// getOwnerReferences returns owner references for the DaemonSet and Pod that owns this process.
// This ensures NodeFeature CRs are garbage collected when the DaemonSet is deleted.
func getOwnerReferences(ctx context.Context, client kubernetes.Interface, namespace, podName string) ([]metav1.OwnerReference, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if podName == "" {
		klog.Info("Pod name not provided, skipping owner reference resolution")
		return nil, nil
	}

	pod, err := client.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get pod %s/%s: %w", namespace, podName, err)
	}

	var dsOwnerRef *metav1.OwnerReference
	for i := range pod.OwnerReferences {
		if pod.OwnerReferences[i].Kind == "DaemonSet" {
			dsOwnerRef = &pod.OwnerReferences[i]
			break
		}
	}

	if dsOwnerRef == nil {
		klog.Info("Pod is not owned by a DaemonSet, skipping owner reference resolution")
		return nil, nil
	}

	controller := true
	ownerRefs := []metav1.OwnerReference{
		{
			APIVersion: dsOwnerRef.APIVersion,
			Kind:       dsOwnerRef.Kind,
			Name:       dsOwnerRef.Name,
			UID:        dsOwnerRef.UID,
			Controller: &controller,
		},
		{
			APIVersion: "v1",
			Kind:       "Pod",
			Name:       pod.Name,
			UID:        pod.UID,
		},
	}

	return ownerRefs, nil
}
