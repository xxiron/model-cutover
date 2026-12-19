/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	karuntime "k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/accept"
	"github.com/xxiron/model-cutover/internal/clock"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// 这个套件跑 envtest：真实的 apiserver + etcd，没有 kubelet、没有 CNI、没有控制器。
// 所以 Deployment 的 status 与 Pod 的 ready 需要测试自己模拟；
// 验收换成 stub，时间换成可快进的假时钟。
//
// envtest 在 Windows 上编译不过（controller-runtime 上游问题），测试统一在 WSL 里跑。

var (
	testContext     context.Context
	cancelTest      context.CancelFunc
	testEnvironment *envtest.Environment
	testConfig      *rest.Config
	k8sClient       client.Client
)

// TestControllers 启动 Ginkgo 套件。
func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
	testContext, cancelTest = context.WithCancel(context.Background())

	By("启动 envtest 环境")
	testEnvironment = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(repoRoot(), "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	if dir := findEnvTestBinaryDir(); dir != "" {
		testEnvironment.BinaryAssetsDirectory = dir
	}

	var err error
	testConfig, err = testEnvironment.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(testConfig).NotTo(BeNil())

	k8sClient, err = client.New(testConfig, client.Options{Scheme: newTestScheme()})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())
})

var _ = AfterSuite(func() {
	By("关闭 envtest 环境")
	cancelTest()
	Expect(testEnvironment.Stop()).To(Succeed())
})

// newTestScheme 注册 client-go 内置类型与本项目 API。
func newTestScheme() *karuntime.Scheme {
	scheme := karuntime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	return scheme
}

// repoRoot 返回仓库根目录（cmd/、api/、internal/ 所在的那一层）。
//
// 用 runtime.Caller 而不是工作目录推导：不同 Go 版本与 IDE 下的工作目录不一致。
func repoRoot() string {
	_, file, _, ok := goruntime.Caller(0)
	if !ok {
		return ""
	}
	// 本文件在 <root>/internal/controller/suite_test.go
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// findEnvTestBinaryDir 返回 envtest 二进制目录（含 etcd / kube-apiserver / kubectl）。
//
// 查找顺序：KUBEBUILDER_ASSETS 环境变量，然后 <repo>/bin/k8s/<version>/。
func findEnvTestBinaryDir() string {
	if value := os.Getenv("KUBEBUILDER_ASSETS"); value != "" {
		return value
	}

	root := repoRoot()
	if root == "" {
		return ""
	}
	base := filepath.Join(root, "bin", "k8s")
	entries, err := os.ReadDir(base)
	if err != nil {
		logf.Log.Info("Envtest binaries not found",
			"path", base,
			"hint", "run hack/bash/fetch-envtest.sh or set KUBEBUILDER_ASSETS")
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		if hasAll(dir, "etcd", "kube-apiserver", "kubectl") {
			return dir
		}
	}
	return ""
}

// hasAll 判断目录下是否三个二进制都在。
func hasAll(dir string, names ...string) bool {
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}

// newTestReconciler 组装一个使用 stub 验收与假时钟的 Reconciler。
func newTestReconciler(apiClient client.Client, injectedClock clock.Clock, verifier accept.Verifier) *Reconciler {
	workloadManager := &workload.Manager{Client: apiClient}
	trafficManager := &traffic.Manager{Client: apiClient, Clock: injectedClock}
	statusStore := &StatusStore{Client: apiClient}

	return &Reconciler{
		Status:   statusStore,
		Events:   &EventRecorder{Recorder: events.NewFakeRecorder(64)},
		Observer: NewObserver(apiClient, workloadManager, trafficManager, verifier, injectedClock),
		Applier:  &Applier{Workloads: workloadManager, Traffic: trafficManager},
		Metrics:  &Metrics{},
	}
}

// stubVerifier 直接返回预设结论，不发 HTTP。
type stubVerifier struct {
	verdict accept.Verdict
}

// Verify 实现 accept.Verifier。
func (s stubVerifier) Verify(context.Context, accept.Target, accept.Config) accept.Verdict {
	if s.verdict.Accepted || s.verdict.Failure != "" {
		return s.verdict
	}
	return accept.Verdict{Accepted: true}
}
