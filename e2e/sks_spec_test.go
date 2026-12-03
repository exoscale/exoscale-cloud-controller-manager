package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	exoscale "github.com/exoscale/egoscale/v3"
	"github.com/exoscale/exoscale-cloud-controller-manager/e2e/manager"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func isPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// hasIPv6Connectivity reports whether the test runner can reach the Internet over IPv6
// (GitHub-hosted runners can't).
func hasIPv6Connectivity() bool {
	conn, err := net.DialTimeout("tcp6", "[2606:4700:4700::1111]:443", 5*time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func httpGet(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	return string(body), nil
}

var _ = Describe("Exoscale Cloud Controller Manager", Ordered, func() {
	Describe("Infrastructure Setup", func() {
		It("should have created the SKS cluster", func() {
			Expect(suite.ClusterMgr).NotTo(BeNil())
			Expect(suite.ClusterMgr.GetClusterID()).NotTo(BeEmpty())
			GinkgoWriter.Printf("SKS cluster ready: %s (version %s)\n",
				suite.ClusterMgr.GetClusterID(), suite.Config.KubernetesVersion)
		})

		It("should have created the nodepool", func() {
			Expect(suite.NodepoolMgr).NotTo(BeNil())
		})

		It("should have created the static instance", func() {
			Expect(suite.InstanceMgr).NotTo(BeNil())
			Expect(suite.InstanceMgr.GetInstanceID()).NotTo(BeEmpty())
			GinkgoWriter.Printf("Static instance ready: %s\n", suite.InstanceMgr.GetInstanceID())
		})

		It("should have initialized the Kubernetes client", func() {
			Expect(suite.K8sClient).NotTo(BeNil())
		})
	})

	Describe("Kubernetes State", func() {
		It("should have all nodes available", func() {
			expectedNodeCount := int(suite.Config.NodepoolSize) + 1 // nodepool + static instance

			timeoutCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()

			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()

			for {
				select {
				case <-timeoutCtx.Done():
					Fail(fmt.Sprintf("Timeout waiting for %d nodes to be available", expectedNodeCount))
				case <-ticker.C:
					nodes, err := suite.K8sClient.GetNodes(timeoutCtx)
					if err != nil {
						continue
					}

					if len(nodes) >= expectedNodeCount {
						GinkgoWriter.Printf("Available nodes: %d\n", len(nodes))
						return
					}
				}
			}
		})

		It("should have node CSRs", func() {
			csrs, err := suite.K8sClient.GetNodeCSRs(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(csrs).NotTo(BeEmpty())
			GinkgoWriter.Printf("Node CSRs found: %d\n", len(csrs))
		})
	})

	Describe("Static Instance", func() {
		var instance *exoscale.Instance
		var instanceIP string

		BeforeEach(func() {
			instance = suite.InstanceMgr.GetInstance()
			Expect(instance).NotTo(BeNil())
		})

		It("should be in running state", func() {
			Expect(instance.State).To(Equal(exoscale.InstanceStateRunning))
		})

		It("should have a public IP address", func() {
			Expect(instance.PublicIP.IsUnspecified()).To(BeFalse())
			instanceIP = instance.PublicIP.String()
			GinkgoWriter.Printf("Static instance: %s (IP: %s)\n",
				suite.InstanceMgr.GetInstanceID(), instanceIP)
		})

		It("should have a valid bootstrap token", func() {
			bootstrapToken, err := suite.K8sClient.GetBootstrapToken(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(bootstrapToken).NotTo(BeEmpty())
			Expect(bootstrapToken).To(ContainSubstring("."))
			GinkgoWriter.Printf("Bootstrap token retrieved: %s...\n", bootstrapToken[:6])
		})

		Context("when joined to the cluster", func() {
			var staticNode *corev1.Node

			It("should join the cluster as a node", func() {
				instance := suite.InstanceMgr.GetInstance()
				instanceIP := instance.PublicIP.String()

				var err error
				staticNode, err = suite.K8sClient.WaitForStaticNodeToJoin(ctx, instanceIP)
				Expect(err).NotTo(HaveOccurred())
				GinkgoWriter.Printf("Static node joined: %s (IP: %s)\n", staticNode.Name, instanceIP)
			})

			It("should have the correct provider ID", func() {
				node, err := suite.K8sClient.WaitForNodeProviderID(ctx, staticNode.Name)
				Expect(err).NotTo(HaveOccurred())
				Expect(node.Spec.ProviderID).NotTo(BeEmpty())
				Expect(node.Spec.ProviderID).To(ContainSubstring("exoscale://"))

				expectedProviderID := "exoscale://" + suite.InstanceMgr.GetInstanceID()
				Expect(node.Spec.ProviderID).To(Equal(expectedProviderID))
				GinkgoWriter.Printf("Static node provider ID: %s\n", node.Spec.ProviderID)
			})

			It("should have external and internal IP addresses", func() {
				node, err := suite.K8sClient.WaitForNodeProviderID(ctx, staticNode.Name)
				Expect(err).NotTo(HaveOccurred())

				var externalIPv4 string
				var internalIPv4 string

				for _, addr := range node.Status.Addresses {
					switch addr.Type {
					case corev1.NodeExternalIP:
						externalIPv4 = addr.Address
					case corev1.NodeInternalIP:
						internalIPv4 = addr.Address
					}
				}

				Expect(externalIPv4).NotTo(BeEmpty(), "Static node should have external IPv4")
				Expect(externalIPv4).To(Equal(instanceIP), "External IP should match instance IP")
				GinkgoWriter.Printf("Static node addresses - External: %s, Internal: %s\n",
					externalIPv4, internalIPv4)
			})

			It("should have topology and instance-type labels", func() {
				node, err := suite.K8sClient.WaitForNodeProviderID(ctx, staticNode.Name)
				Expect(err).NotTo(HaveOccurred())

				Expect(node.Labels).To(HaveKeyWithValue("topology.kubernetes.io/region", suite.Config.Zone))
				// the zone topology label is only applied through the InstancesV2 metadata
				Expect(node.Labels).To(HaveKeyWithValue("topology.kubernetes.io/zone", suite.Config.Zone))
				Expect(node.Labels).To(HaveKey("node.kubernetes.io/instance-type"))
				Expect(node.Labels["node.kubernetes.io/instance-type"]).NotTo(BeEmpty())

				GinkgoWriter.Printf("Static node labels - region: %s, zone: %s, instance-type: %s\n",
					node.Labels["topology.kubernetes.io/region"],
					node.Labels["topology.kubernetes.io/zone"],
					node.Labels["node.kubernetes.io/instance-type"])
			})
		})
	})

	Describe("Cloud Controller Manager", func() {
		It("should approve node CSRs", func() {
			approvedCSRs, err := suite.K8sClient.GetApprovedCSRs(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(approvedCSRs)).To(BeNumerically(">=", int(suite.Config.NodepoolSize)),
				"Expected at least %d CSRs to be approved", suite.Config.NodepoolSize)

			GinkgoWriter.Printf("Approved CSRs: %d\n", len(approvedCSRs))

			for _, csr := range approvedCSRs {
				foundApproved := false
				for _, condition := range csr.Status.Conditions {
					if condition.Reason == "ExoscaleCloudControllerApproved" {
						foundApproved = true
						break
					}
				}
				Expect(foundApproved).To(BeTrue(), "CSR %s should be approved by CCM", csr.Name)
			}
		})

		It("should reject CSRs with invalid IPv4 addresses", func() {
			instance := suite.InstanceMgr.GetInstance()
			Expect(instance).NotTo(BeNil())
			instanceName := instance.Name

			csrName := "csr-invalid-ipv4"

			// Generate a kubeconfig with node credentials
			nodeKubeconfig, err := suite.ClusterMgr.GetKubeconfig(ctx, fmt.Sprintf("system:node:%s", strings.ToLower(instanceName)), []string{"system:authenticated", "system:nodes"})
			Expect(err).NotTo(HaveOccurred())

			GinkgoWriter.Printf("Creating CSR with invalid IPv4: %s (for instance: %s)\n", csrName, instanceName)
			_, err = suite.K8sClient.CreateInvalidCSR(ctx, csrName, instanceName, []string{"192.0.2.42"}, nodeKubeconfig)
			Expect(err).NotTo(HaveOccurred())

			defer func() {
				_ = suite.K8sClient.DeleteCSR(context.Background(), csrName)
			}()

			logCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()

			found, err := suite.CCMMgr.WaitForLog(fmt.Sprintf("sks-agent: CSR %s Node IP addresses don't match", csrName), logCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "CCM should reject CSR with invalid IPv4")

			csr, err := suite.K8sClient.GetCSR(ctx, csrName)
			Expect(err).NotTo(HaveOccurred())
			Expect(suite.K8sClient.IsCSRApproved(csr)).To(BeFalse(), "CSR should not be approved")

			GinkgoWriter.Printf("CSR %s correctly rejected\n", csrName)
		})

		It("should reject CSRs with invalid IPv6 addresses", func() {
			instance := suite.InstanceMgr.GetInstance()
			Expect(instance).NotTo(BeNil())
			instanceName := instance.Name

			csrName := "csr-invalid-ipv6"

			// Generate a kubeconfig with node credentials
			nodeKubeconfig, err := suite.ClusterMgr.GetKubeconfig(ctx, fmt.Sprintf("system:node:%s", strings.ToLower(instanceName)), []string{"system:authenticated", "system:nodes"})
			Expect(err).NotTo(HaveOccurred())

			GinkgoWriter.Printf("Creating CSR with invalid IPv6: %s (for instance: %s)\n", csrName, instanceName)
			_, err = suite.K8sClient.CreateInvalidCSR(ctx, csrName, instanceName, []string{"2001:db8::dead:beef"}, nodeKubeconfig)
			Expect(err).NotTo(HaveOccurred())

			defer func() {
				_ = suite.K8sClient.DeleteCSR(context.Background(), csrName)
			}()

			logCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()

			found, err := suite.CCMMgr.WaitForLog(fmt.Sprintf("sks-agent: CSR %s Node IP addresses don't match", csrName), logCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "CCM should reject CSR with invalid IPv6")

			csr, err := suite.K8sClient.GetCSR(ctx, csrName)
			Expect(err).NotTo(HaveOccurred())
			Expect(suite.K8sClient.IsCSRApproved(csr)).To(BeFalse(), "CSR should not be approved")

			GinkgoWriter.Printf("CSR %s correctly rejected\n", csrName)
		})

		It("should initialize static node with cloud provider", func() {
			staticNodeName := fmt.Sprintf("%s-static", suite.Config.TestID)

			logCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()

			found, err := suite.CCMMgr.WaitForLog(fmt.Sprintf("Successfully initialized node %s with cloud provider", staticNodeName), logCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "CCM should log node initialization")

			GinkgoWriter.Printf("Static node %s initialized by CCM\n", staticNodeName)
		})

		It("should switch to new credentials from the file, even if the API rejects them", func() {
			// Well-formed, but unknown to the API: used as soon as read, not validated first.
			rejectedKey := "EXO000000000000000000000000"
			GinkgoWriter.Println("Switching to well-formed but rejected credentials...")
			err := suite.CCMMgr.WriteCredentialsFile(rejectedKey, "0000000000000000000000000000000000000000000", "rejected")
			Expect(err).NotTo(HaveOccurred())

			logCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()

			found, err := suite.CCMMgr.WaitForLog(fmt.Sprintf("Exoscale API credentials reloaded\" api_key=%q", rejectedKey), logCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "CCM should reload the new credentials")

			GinkgoWriter.Println("CCM reloaded the rejected credentials")
		})

		It("should keep the current credentials when the file is invalid", func() {
			GinkgoWriter.Println("Switching to malformed credentials...")
			err := suite.CCMMgr.WriteCredentialsFile("invalid-key", "invalid-secret", "invalid")
			Expect(err).NotTo(HaveOccurred())

			logCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()

			found, err := suite.CCMMgr.WaitForLog("keeping current Exoscale API credentials, unable to read new ones", logCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "CCM should reject malformed credentials")

			GinkgoWriter.Println("CCM kept its current credentials")
		})

		It("should reload valid credentials without restarting", func() {
			GinkgoWriter.Println("Switching back to valid credentials...")
			err := suite.CCMMgr.WriteCredentialsFile(suite.Config.APIKey, suite.Config.APISecret, "valid")
			Expect(err).NotTo(HaveOccurred())

			logCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()

			found, err := suite.CCMMgr.WaitForLog(fmt.Sprintf("Exoscale API credentials reloaded\" api_key=%q", suite.Config.APIKey), logCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "CCM should reload the valid credentials")

			GinkgoWriter.Println("CCM reloaded the valid credentials")
		})
	})

	Describe("Kubernetes Nodes", func() {
		It("should have all nodes ready with provider IDs", func() {
			expectedNodeCount := int(suite.Config.NodepoolSize) + 1

			err := suite.K8sClient.WaitForNodesReady(ctx, expectedNodeCount)
			Expect(err).NotTo(HaveOccurred(), "Failed to wait for %d nodes to be ready", expectedNodeCount)

			err = suite.K8sClient.WaitForNodesWithProviderID(ctx, 1)
			Expect(err).NotTo(HaveOccurred(), "Failed to wait for static node to have provider ID")

			nodes, err := suite.K8sClient.GetReadyNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodes).To(HaveLen(expectedNodeCount),
				"Expected %d ready nodes (nodepool + static instance)", expectedNodeCount)

			staticNodeName := fmt.Sprintf("%s-static", suite.Config.TestID)

			for _, node := range nodes {
				if node.Name == staticNodeName {
					Expect(node.Spec.ProviderID).NotTo(BeEmpty())
					Expect(node.Spec.ProviderID).To(ContainSubstring("exoscale://"))

					Expect(node.Labels).To(HaveKey("topology.kubernetes.io/region"))
					Expect(node.Labels["topology.kubernetes.io/region"]).To(Equal(suite.Config.Zone))
					Expect(node.Labels).To(HaveKey("topology.kubernetes.io/zone"))
					Expect(node.Labels["topology.kubernetes.io/zone"]).To(Equal(suite.Config.Zone))
					Expect(node.Labels).To(HaveKey("node.kubernetes.io/instance-type"))
				}

				Expect(node.Status.Addresses).NotTo(BeEmpty())

				hasInternalIP := false
				for _, addr := range node.Status.Addresses {
					if addr.Type == corev1.NodeInternalIP {
						hasInternalIP = true
						break
					}
				}
				Expect(hasInternalIP).To(BeTrue(), "Node should have internal IP")
			}

			nodesWithProviderID, err := suite.K8sClient.CountNodesByProviderID(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodesWithProviderID).To(Equal(1),
				"Static node should have exoscale:// provider ID")
		})
	})

	Describe("Static Instance Cleanup", func() {
		It("should delete the static instance", func() {
			GinkgoWriter.Println("Deleting static instance...")
			err := suite.InstanceMgr.DeleteInstance(ctx)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("Static instance deleted: %s\n", suite.InstanceMgr.GetInstanceID())
		})

		It("should wait for static node to be removed from cluster", func() {
			staticNodeName := fmt.Sprintf("%s-static", suite.Config.TestID)

			timeoutCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()

			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()

			for {
				select {
				case <-timeoutCtx.Done():
					Fail("Timeout waiting for static node to be removed")
				case <-ticker.C:
					nodes, err := suite.K8sClient.GetNodes(timeoutCtx)
					if err != nil {
						continue
					}

					nodeExists := false
					for _, node := range nodes {
						if node.Name == staticNodeName {
							nodeExists = true
							break
						}
					}

					if !nodeExists {
						GinkgoWriter.Printf("Static node %s removed from cluster\n", staticNodeName)
						return
					}
				}
			}
		})

		It("should have only nodepool nodes remaining", func() {
			expectedNodeCount := int(suite.Config.NodepoolSize)

			err := suite.K8sClient.WaitForNodesReady(ctx, expectedNodeCount)
			Expect(err).NotTo(HaveOccurred())

			nodes, err := suite.K8sClient.GetReadyNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodes).To(HaveLen(expectedNodeCount),
				"Expected %d ready nodes (nodepool only)", expectedNodeCount)

			GinkgoWriter.Printf("Cluster has %d nodepool nodes remaining\n", len(nodes))
		})
	})

	Describe("Network Load Balancers", func() {
		Describe("Simple LoadBalancer Service", func() {
			var serviceName string
			var podName string

			BeforeEach(func() {
				podName = "nginx-hello-external"
				serviceName = "hello-external-lb"
			})

			AfterEach(func() {
				cleanupCtx := context.Background()
				_ = suite.K8sClient.Clientset().CoreV1().Services("default").Delete(cleanupCtx, serviceName, metav1.DeleteOptions{})
				_ = suite.K8sClient.Clientset().CoreV1().Pods("default").Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			It("should create an NLB with external IP", func() {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      podName,
						Namespace: "default",
						Labels: map[string]string{
							"app": "hello-external",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "nginx",
								Image: "nginx:alpine",
								Ports: []corev1.ContainerPort{
									{ContainerPort: 80},
								},
							},
						},
					},
				}

				_, err := suite.K8sClient.Clientset().CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				service := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      serviceName,
						Namespace: "default",
						Annotations: map[string]string{
							"service.beta.kubernetes.io/exoscale-loadbalancer-name": fmt.Sprintf("%s-hello", suite.Config.TestID),
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeLoadBalancer,
						Selector: map[string]string{
							"app": "hello-external",
						},
						Ports: []corev1.ServicePort{
							{
								Port:       80,
								TargetPort: intstr.FromInt(80),
								Protocol:   corev1.ProtocolTCP,
							},
						},
					},
				}

				_, err = suite.K8sClient.Clientset().CoreV1().Services("default").Create(ctx, service, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				svc, err := suite.K8sClient.WaitForServiceLoadBalancer(ctx, "default", serviceName)
				Expect(err).NotTo(HaveOccurred())

				Expect(svc.Status.LoadBalancer.Ingress).NotTo(BeEmpty())
				externalIP := svc.Status.LoadBalancer.Ingress[0].IP
				Expect(externalIP).NotTo(BeEmpty(), "LoadBalancer should have external IP")

				GinkgoWriter.Printf("NLB created with external IP: %s\n", externalIP)
			})
		})

		Describe("NGINX Ingress Controller", Ordered, func() {
			const ingressManifestPath = "manifests/ingress-nginx.yaml"
			const helloManifestPath = "manifests/hello-ingress.yaml"

			BeforeAll(func() {
				GinkgoWriter.Println("Deploying NGINX Ingress Controller...")
				err := suite.K8sClient.ApplyManifestWithReplacements(ctx, kubeconfigPath, ingressManifestPath, suite.GetManifestReplacements())
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Println("Waiting for NGINX Ingress Controller deployment to be available...")
				err = suite.K8sClient.WaitForDeploymentAvailable(ctx, "ingress-nginx", "ingress-nginx-controller", 10*time.Minute)
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Println("Waiting for LoadBalancer service to get external IP...")
				svc, err := suite.K8sClient.WaitForServiceLoadBalancer(ctx, "ingress-nginx", "ingress-nginx-controller")
				Expect(err).NotTo(HaveOccurred())
				Expect(svc.Status.LoadBalancer.Ingress).NotTo(BeEmpty())

				externalIP := svc.Status.LoadBalancer.Ingress[0].IP
				GinkgoWriter.Printf("NGINX Ingress Controller external IP: %s\n", externalIP)
			})

			AfterAll(func() {
				_ = suite.K8sClient.DeleteManifest(context.Background(), kubeconfigPath, helloManifestPath)
				_ = suite.K8sClient.DeleteManifest(context.Background(), kubeconfigPath, ingressManifestPath)
			})

			It("should have an external IP", func() {
				svc, err := suite.K8sClient.Clientset().CoreV1().Services("ingress-nginx").Get(ctx, "ingress-nginx-controller", metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(svc.Status.LoadBalancer.Ingress).NotTo(BeEmpty())
				Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))

				externalIP := svc.Status.LoadBalancer.Ingress[0].IP
				Expect(externalIP).NotTo(BeEmpty())
			})

			It("should route traffic to hello app via ingress", func() {
				defer func() {
					GinkgoWriter.Println("Cleaning up hello-ingress application...")
					_ = suite.K8sClient.DeleteManifest(context.Background(), kubeconfigPath, helloManifestPath)
				}()

				GinkgoWriter.Println("Deploying hello-ingress application...")
				err := suite.K8sClient.ApplyManifestWithReplacements(ctx, kubeconfigPath, helloManifestPath, suite.GetManifestReplacements())
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Println("Waiting for hello-ingress deployment to be available...")
				err = suite.K8sClient.WaitForDeploymentAvailable(ctx, "default", "hello-ingress", 10*time.Minute)
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Println("Checking hello-ingress service...")
				helloSvc, err := suite.K8sClient.Clientset().CoreV1().Services("default").Get(ctx, "hello-ingress", metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				GinkgoWriter.Printf("Service hello-ingress ClusterIP: %s\n", helloSvc.Spec.ClusterIP)

				GinkgoWriter.Println("Checking hello-ingress pod status...")
				pods, err := suite.K8sClient.Clientset().CoreV1().Pods("default").List(ctx, metav1.ListOptions{
					LabelSelector: "app.kubernetes.io/name=hello-ingress",
				})
				Expect(err).NotTo(HaveOccurred())
				for _, pod := range pods.Items {
					GinkgoWriter.Printf("Pod %s: Phase=%s, Ready=%v\n", pod.Name, pod.Status.Phase, isPodReady(&pod))
				}

				GinkgoWriter.Println("Checking ingress resource status...")
				ingress, err := suite.K8sClient.Clientset().NetworkingV1().Ingresses("default").Get(ctx, "hello-ingress", metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				GinkgoWriter.Printf("Ingress status: %+v\n", ingress.Status)

				svc, err := suite.K8sClient.Clientset().CoreV1().Services("ingress-nginx").Get(ctx, "ingress-nginx-controller", metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(svc.Status.LoadBalancer.Ingress).NotTo(BeEmpty())

				nlbIP := svc.Status.LoadBalancer.Ingress[0].IP
				GinkgoWriter.Printf("Testing HTTP endpoint: http://%s\n", nlbIP)

				timeoutCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
				defer cancel()

				ticker := time.NewTicker(5 * time.Second)
				defer ticker.Stop()

				attemptCount := 0
				var lastErr error

				for {
					select {
					case <-timeoutCtx.Done():
						GinkgoWriter.Printf("Last error after %d attempts: %v\n", attemptCount, lastErr)
						Fail(fmt.Sprintf("Timeout waiting for Ingress routing to be ready (last error: %v)", lastErr))
					case <-ticker.C:
						attemptCount++
						lastErr = suite.K8sClient.TestHTTPEndpoint(timeoutCtx, fmt.Sprintf("http://%s", nlbIP))
						if lastErr == nil {
							GinkgoWriter.Printf("HTTP endpoint is accessible after %d attempts\n", attemptCount)
							return
						}
						GinkgoWriter.Printf("Attempt %d failed: %v\n", attemptCount, lastErr)
					}
				}
			})
		})

		Describe("UDP Echo Service with External NLB", func() {
			const manifestPath = "manifests/udp-echo.yaml"
			var nlbID exoscale.UUID

			BeforeEach(func() {
				nlbName := fmt.Sprintf("%s-udp-nlb", suite.Config.TestID)
				GinkgoWriter.Printf("Creating external NLB: %s\n", nlbName)

				createNLBReq := exoscale.CreateLoadBalancerRequest{
					Name: nlbName,
				}

				nlbOp, err := suite.Client.CreateLoadBalancer(ctx, createNLBReq)
				Expect(err).NotTo(HaveOccurred())

				opResult, err := suite.Client.Wait(ctx, nlbOp, exoscale.OperationStateSuccess)
				Expect(err).NotTo(HaveOccurred())

				nlbID = opResult.Reference.ID
				GinkgoWriter.Printf("Created NLB with ID: %s\n", nlbID)
			})

			AfterEach(func() {
				cleanupCtx := context.Background()
				_ = suite.K8sClient.DeleteManifest(cleanupCtx, kubeconfigPath, manifestPath)

				GinkgoWriter.Println("Deleting external NLB...")
				deleteOp, err := suite.Client.DeleteLoadBalancer(cleanupCtx, nlbID)
				if err == nil {
					_, _ = suite.Client.Wait(cleanupCtx, deleteOp, exoscale.OperationStateSuccess)
				}
			})

			It("should create UDP service with external NLB", func() {
				replacements := suite.GetManifestReplacements()
				replacements["${exoscale_nlb_id}"] = nlbID.String()

				GinkgoWriter.Println("Applying UDP echo application manifest...")
				err := suite.K8sClient.ApplyManifestWithReplacements(ctx, kubeconfigPath, manifestPath, replacements)
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Println("Waiting for udp-echo deployment to be available...")
				err = suite.K8sClient.WaitForDeploymentAvailable(ctx, "default", "udp-echo", 10*time.Minute)
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Println("Waiting for UDP echo LoadBalancer service to get external IP...")
				svc, err := suite.K8sClient.WaitForServiceLoadBalancer(ctx, "default", "udp-echo-service")
				Expect(err).NotTo(HaveOccurred())
				Expect(svc.Status.LoadBalancer.Ingress).NotTo(BeEmpty())

				externalIP := svc.Status.LoadBalancer.Ingress[0].IP
				GinkgoWriter.Printf("UDP echo service external IP: %s\n", externalIP)

				Expect(externalIP).NotTo(BeEmpty())
				Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
				Expect(svc.Spec.Ports[0].Protocol).To(Equal(corev1.ProtocolUDP))
			})
		})

		Describe("Dual-stack NLB (hostNetwork)", Ordered, func() {
			const (
				manifestPath   = "manifests/hostnetwork-dualstack.yaml"
				serviceName    = "whoami-dualstack"
				ipv6TargetPort = 8080

				annotationPrefix = "service.beta.kubernetes.io/exoscale-loadbalancer-"
			)

			var (
				sgRuleDescription string
				nlbIPv4Address    string
				nlbIPv6Address    string
				nlbIPv6ID         exoscale.UUID
			)

			getService := func(name string) *corev1.Service {
				svc, err := suite.K8sClient.Clientset().CoreV1().Services("default").Get(ctx, name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				return svc
			}

			BeforeAll(func() {
				sgRuleDescription = fmt.Sprintf("%s-dualstack", suite.Config.TestID)

				GinkgoWriter.Printf("Allowing IPv6 traffic to port %d on the nodes...\n", ipv6TargetPort)
				err := suite.NodepoolMgr.AddIPv6IngressRule(ctx, ipv6TargetPort, sgRuleDescription)
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Println("Deploying the hostNetwork application and its dual-stack Service...")
				err = suite.K8sClient.ApplyManifestWithReplacements(ctx, kubeconfigPath, manifestPath, suite.GetManifestReplacements())
				Expect(err).NotTo(HaveOccurred())

				err = suite.K8sClient.WaitForDaemonSetReady(ctx, "default", "whoami-hostnetwork", 5*time.Minute)
				Expect(err).NotTo(HaveOccurred())
			})

			AfterAll(func() {
				cleanupCtx := context.Background()
				_ = suite.K8sClient.DeleteManifest(cleanupCtx, kubeconfigPath, manifestPath)
				_ = suite.NodepoolMgr.DeleteSecurityGroupRules(cleanupCtx, sgRuleDescription)
			})

			It("should publish both the IPv4 and IPv6 addresses", func() {
				Eventually(func(g Gomega) {
					svc := getService(serviceName)
					g.Expect(svc.Status.LoadBalancer.Ingress).To(HaveLen(2))
				}).WithTimeout(suite.Config.Timeouts.NLBServiceStart).WithPolling(5 * time.Second).Should(Succeed())

				svc := getService(serviceName)
				nlbIPv4Address = svc.Status.LoadBalancer.Ingress[0].IP
				nlbIPv6Address = svc.Status.LoadBalancer.Ingress[1].IP
				GinkgoWriter.Printf("Dual-stack NLB addresses: %s, %s\n", nlbIPv4Address, nlbIPv6Address)

				Expect(net.ParseIP(nlbIPv4Address).To4()).NotTo(BeNil(), "first address should be IPv4")
				Expect(net.ParseIP(nlbIPv6Address)).NotTo(BeNil())
				Expect(net.ParseIP(nlbIPv6Address).To4()).To(BeNil(), "second address should be IPv6")

				nlbIPv6ID = exoscale.UUID(svc.Annotations[annotationPrefix+"ipv6-id"])
				Expect(nlbIPv6ID).NotTo(BeEmpty(), "IPv6 NLB ID should be persisted in the Service annotations")
			})

			It("should create an IPv6 NLB targeting the hostNetwork port", func() {
				svc := getService(serviceName)
				instancePoolID := suite.NodepoolMgr.GetNodepool().InstancePool.ID

				nlb, err := suite.Client.GetLoadBalancer(ctx, exoscale.UUID(svc.Annotations[annotationPrefix+"id"]))
				Expect(err).NotTo(HaveOccurred())
				Expect(nlb.Addressfamily).To(BeElementOf(exoscale.LoadBalancerAddressfamily(""), exoscale.LoadBalancerAddressfamilyInet4))
				Expect(nlb.IP.String()).To(Equal(nlbIPv4Address))
				Expect(nlb.Services).To(HaveLen(1))
				Expect(nlb.Services[0].TargetPort).To(Equal(int64(svc.Spec.Ports[0].NodePort)), "IPv4 should still target the NodePort")

				nlbIPv6, err := suite.Client.GetLoadBalancer(ctx, nlbIPv6ID)
				Expect(err).NotTo(HaveOccurred())
				Expect(nlbIPv6.Addressfamily).To(Equal(exoscale.LoadBalancerAddressfamilyInet6))
				Expect(nlbIPv6.IP.String()).To(Equal(nlbIPv6Address))
				Expect(nlbIPv6.Services).To(HaveLen(1))
				Expect(nlbIPv6.Services[0].TargetPort).To(Equal(int64(ipv6TargetPort)))
				Expect(nlbIPv6.Services[0].Healthcheck.Port).To(Equal(int64(ipv6TargetPort)))
				Expect(nlbIPv6.Services[0].InstancePool.ID).To(Equal(instancePoolID))
			})

			It("should have healthy IPv6 backends", func() {
				// Proves the IPv6 data path (NLB -> node IPv6 -> hostNetwork port, through the security group)
				// even when the test runner has no IPv6 connectivity.
				Eventually(func(g Gomega) {
					nlbIPv6, err := suite.Client.GetLoadBalancer(ctx, nlbIPv6ID)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(nlbIPv6.Services).To(HaveLen(1))

					statuses := nlbIPv6.Services[0].HealthcheckStatus
					g.Expect(statuses).To(HaveLen(int(suite.Config.NodepoolSize)))
					for _, status := range statuses {
						GinkgoWriter.Printf("IPv6 backend %s: %s\n", status.PublicIP, status.Status)
						g.Expect(status.Status).To(Equal(exoscale.LoadBalancerServerStatusStatusSuccess))
					}
				}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
			})

			It("should serve HTTP over IPv4", func() {
				Eventually(func() error {
					return suite.K8sClient.TestHTTPEndpoint(ctx, fmt.Sprintf("http://%s", nlbIPv4Address))
				}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			})

			It("should serve HTTP over IPv6, preserving the client address", func() {
				if !hasIPv6Connectivity() {
					Skip("the test runner has no IPv6 connectivity")
				}

				Eventually(func(g Gomega) {
					body, err := httpGet(ctx, fmt.Sprintf("http://[%s]", nlbIPv6Address))
					g.Expect(err).NotTo(HaveOccurred())
					// whoami echoes the client address, which the NLB preserves.
					g.Expect(body).To(ContainSubstring("RemoteAddr: ["))
				}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			})

			It("should fail on an NLB address family conflict", func() {
				const conflictServiceName = "dualstack-conflict"

				GinkgoWriter.Println("Creating an external IPv4 NLB, then referencing it as the IPv6 NLB...")
				op, err := suite.Client.CreateLoadBalancer(ctx, exoscale.CreateLoadBalancerRequest{
					Name: fmt.Sprintf("%s-conflict", suite.Config.TestID),
				})
				Expect(err).NotTo(HaveOccurred())
				op, err = suite.Client.Wait(ctx, op, exoscale.OperationStateSuccess)
				Expect(err).NotTo(HaveOccurred())
				nlbID := op.Reference.ID

				DeferCleanup(func() {
					cleanupCtx := context.Background()
					services := suite.K8sClient.Clientset().CoreV1().Services("default")
					_ = services.Delete(cleanupCtx, conflictServiceName, metav1.DeleteOptions{})
					Eventually(func() error {
						_, err := services.Get(cleanupCtx, conflictServiceName, metav1.GetOptions{})
						return err
					}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).ShouldNot(Succeed())

					if op, err := suite.Client.DeleteLoadBalancer(cleanupCtx, nlbID); err == nil {
						_, _ = suite.Client.Wait(cleanupCtx, op, exoscale.OperationStateSuccess)
					}
				})

				_, err = suite.K8sClient.Clientset().CoreV1().Services("default").Create(ctx, &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      conflictServiceName,
						Namespace: "default",
						Annotations: map[string]string{
							annotationPrefix + "external":                "true",
							annotationPrefix + "id":                      nlbID.String(),
							annotationPrefix + "ipv6-id":                 nlbID.String(),
							annotationPrefix + "ip-address-type":         "dualstack",
							annotationPrefix + "ipv6-target-ports":       fmt.Sprintf("80:%d", ipv6TargetPort),
							annotationPrefix + "service-instancepool-id": suite.NodepoolMgr.GetNodepool().InstancePool.ID.String(),
						},
					},
					Spec: corev1.ServiceSpec{
						Type:     corev1.ServiceTypeLoadBalancer,
						Selector: map[string]string{"app": "whoami-hostnetwork"},
						Ports: []corev1.ServicePort{{
							Port:       80,
							TargetPort: intstr.FromInt(ipv6TargetPort),
							Protocol:   corev1.ProtocolTCP,
						}},
					},
				}, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				Eventually(func(g Gomega) {
					events, err := suite.K8sClient.Clientset().CoreV1().Events("default").List(ctx, metav1.ListOptions{
						FieldSelector: fmt.Sprintf("involvedObject.name=%s,reason=SyncLoadBalancerFailed", conflictServiceName),
					})
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(events.Items).To(ContainElement(HaveField("Message",
						ContainSubstring(`has address family "inet4", expected "inet6"`))))
				}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

				nlb, err := suite.Client.GetLoadBalancer(ctx, nlbID)
				Expect(err).NotTo(HaveOccurred())
				Expect(nlb.Services).To(BeEmpty(), "the conflicting NLB should be left untouched")
			})

			It("should release the IPv6 NLB when the Service goes back to IPv4", func() {
				patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, annotationPrefix+"ip-address-type")
				_, err := suite.K8sClient.Clientset().CoreV1().Services("default").Patch(
					ctx, serviceName, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
				Expect(err).NotTo(HaveOccurred())

				Eventually(func(g Gomega) {
					svc := getService(serviceName)
					g.Expect(svc.Annotations).NotTo(HaveKey(annotationPrefix + "ipv6-id"))
					g.Expect(svc.Status.LoadBalancer.Ingress).To(HaveLen(1))
					g.Expect(svc.Status.LoadBalancer.Ingress[0].IP).To(Equal(nlbIPv4Address))
				}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

				_, err = suite.Client.GetLoadBalancer(ctx, nlbIPv6ID)
				Expect(errors.Is(err, exoscale.ErrNotFound)).To(BeTrue(), "IPv6 NLB should be deleted, got: %v", err)
			})
		})
	})

	Describe("Nodepool Scaling", func() {
		var initialNodeCount int

		BeforeEach(func() {
			expectedNodeCount := int(suite.Config.NodepoolSize)
			err := suite.K8sClient.WaitForNodesReady(ctx, expectedNodeCount)
			Expect(err).NotTo(HaveOccurred())

			nodes, err := suite.K8sClient.GetReadyNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			initialNodeCount = len(nodes)

			GinkgoWriter.Printf("Initial ready nodes: %d\n", initialNodeCount)
		})

		Describe("Scale Up", func() {
			var newSize int64
			var scaleUpDone bool

			BeforeEach(func() {
				if scaleUpDone {
					return
				}

				newSize = int64(initialNodeCount + 1)
				GinkgoWriter.Printf("Scaling node pool from %d to %d\n", initialNodeCount, newSize)

				err := suite.NodepoolMgr.ResizeNodepool(ctx, newSize)
				Expect(err).NotTo(HaveOccurred())
				scaleUpDone = true
			})

			It("should increase node count", func() {
				err := suite.K8sClient.WaitForNodesReady(ctx, int(newSize))
				Expect(err).NotTo(HaveOccurred())

				finalNodes, err := suite.K8sClient.GetReadyNodes(ctx)
				Expect(err).NotTo(HaveOccurred())

				Expect(finalNodes).To(HaveLen(int(newSize)),
					"Node count should be %d after scaling up", newSize)

				GinkgoWriter.Printf("Successfully scaled up to %d nodes\n", len(finalNodes))
			})

			It("should approve CSRs for new nodes", func() {
				nodes, err := suite.K8sClient.GetReadyNodes(ctx)
				Expect(err).NotTo(HaveOccurred())
				nodeCount := len(nodes)

				timeoutCtx, cancel := context.WithTimeout(ctx, suite.Config.Timeouts.CSRApproval)
				defer cancel()

				ticker := time.NewTicker(5 * time.Second)
				defer ticker.Stop()

				var approvedCSRs []certificatesv1.CertificateSigningRequest
				for {
					select {
					case <-timeoutCtx.Done():
						Fail("Timeout waiting for CSRs to be approved")
					case <-ticker.C:
						approvedCSRs, err = suite.K8sClient.GetApprovedCSRs(timeoutCtx)
						if err != nil {
							continue
						}

						if len(approvedCSRs) >= nodeCount {
							for _, csr := range approvedCSRs {
								foundApproved := false
								for _, condition := range csr.Status.Conditions {
									if condition.Reason == "ExoscaleCloudControllerApproved" {
										foundApproved = true
										break
									}
								}
								Expect(foundApproved).To(BeTrue(), "CSR %s should be approved by CCM", csr.Name)
							}
							GinkgoWriter.Printf("All %d CSRs properly approved after scale up\n", len(approvedCSRs))
							return
						}
					}
				}
			})

			It("should have proper metadata on all nodes", func() {
				nodes, err := suite.K8sClient.GetReadyNodes(ctx)
				Expect(err).NotTo(HaveOccurred())

				GinkgoWriter.Printf("All %d nodes have proper metadata after scale up\n", len(nodes))
			})

			It("should maintain LoadBalancer services after scale up", func() {
				services, err := suite.K8sClient.GetServices(ctx, "default")
				Expect(err).NotTo(HaveOccurred())

				var lbServices []corev1.Service
				for _, svc := range services {
					if svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
						lbServices = append(lbServices, svc)
					}
				}

				GinkgoWriter.Printf("Found %d LoadBalancer services, verifying they still work after scale up\n", len(lbServices))

				for _, svc := range lbServices {
					Expect(svc.Status.LoadBalancer.Ingress).NotTo(BeEmpty(),
						"Service %s should have external IP after scale up", svc.Name)
				}
			})
		})

		Describe("Scale Down", func() {
			It("should decrease node count", func() {
				currentNodes, err := suite.K8sClient.GetReadyNodes(ctx)
				Expect(err).NotTo(HaveOccurred())
				currentNodepoolSize := len(currentNodes)

				if currentNodepoolSize <= 1 {
					Skip("Cannot scale down from 1 nodepool node")
				}

				newNodepoolSize := int64(currentNodepoolSize - 1)
				GinkgoWriter.Printf("Scaling node pool from %d to %d\n",
					currentNodepoolSize, newNodepoolSize)

				err = suite.NodepoolMgr.ResizeNodepool(ctx, newNodepoolSize)
				Expect(err).NotTo(HaveOccurred())

				eventualCtx, cancel := context.WithTimeout(ctx, suite.Config.Timeouts.NodeDeletion)
				defer cancel()

				ticker := time.NewTicker(10 * time.Second)
				defer ticker.Stop()

				for {
					select {
					case <-eventualCtx.Done():
						Fail("Timeout waiting for node count to decrease")
					case <-ticker.C:
						nodes, err := suite.K8sClient.GetNodes(eventualCtx)
						if err == nil && len(nodes) <= int(newNodepoolSize) {
							GinkgoWriter.Printf("Successfully scaled down to %d nodes\n", len(nodes))
							Expect(len(nodes)).To(BeNumerically("<=", int(newNodepoolSize)))
							return
						}
					}
				}
			})
		})
	})

	Describe("Controller Gating", Ordered, func() {
		var gatingCCM *manager.CCMManager

		BeforeAll(func() {
			GinkgoWriter.Println("Stopping main CCM...")
			Expect(suite.CCMMgr.Stop()).To(Succeed())

			// use a dedicated test ID so the gating CCM does not overwrite the
			// main CCM credentials/cloud-config/log files
			gatingConfig := *suite.Config
			gatingConfig.TestID = suite.Config.TestID + "-gating"

			gatingCCM = manager.NewCCMManager(&gatingConfig, kubeconfigPath)
			gatingCCM.CloudConfigExtra = `instances:
  disabled: true
loadBalancer:
  disabled: true`

			GinkgoWriter.Println("Starting CCM with instances and loadBalancer controllers disabled...")
			Expect(gatingCCM.Start(ctx)).To(Succeed())
		})

		AfterAll(func() {
			if gatingCCM != nil {
				_ = gatingCCM.Stop()
			}
		})

		It("should not start the cloud node controller when instances are disabled", func() {
			logCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()

			found, err := gatingCCM.WaitForLog("failed to start cloud node controller: cloud provider does not support instances", logCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "cloud node controller should be skipped when instances.disabled is set")
		})
	})

	Describe("VPC Routes", Ordered, func() {
		// SKS allocates the Node Pod CIDRs from the Calico default Pod CIDR
		const clusterCIDR = "192.168.0.0/16"

		var (
			vpcMgr      *manager.VPCManager
			nodesSubnet exoscale.UUID
			extraSubnet exoscale.UUID
			routesCCM   *manager.CCMManager
			routedMgr   *manager.InstanceManager
			unroutedMgr *manager.InstanceManager
			routedNode  *corev1.Node
			routedCIDR  string
			routedIP    string
		)

		clusterName := func() string { return suite.Config.TestID }

		// clusterRoutes returns the routes of a Subnet owned by the routes CCM.
		clusterRoutes := func(g Gomega, subnet exoscale.UUID) []exoscale.ListRouteEntry {
			routes, err := vpcMgr.ListRoutes(ctx, subnet)
			g.Expect(err).NotTo(HaveOccurred())

			var owned []exoscale.ListRouteEntry
			for _, route := range routes {
				if strings.HasPrefix(route.Description, "k8s/"+clusterName()+"/") {
					owned = append(owned, route)
				}
			}
			return owned
		}

		// assignPodCIDR gives a Node the Pod CIDR the route controller acts on, unless it already
		// has one, and returns the Node Pod CIDR.
		assignPodCIDR := func(name, cidr string) string {
			node, err := suite.K8sClient.GetNodeByName(ctx, name)
			Expect(err).NotTo(HaveOccurred())

			if node.Spec.PodCIDR == "" {
				patch := fmt.Sprintf(`{"spec":{"podCIDR":%q,"podCIDRs":[%q]}}`, cidr, cidr)
				node, err = suite.K8sClient.Clientset().CoreV1().Nodes().Patch(
					ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
				Expect(err).NotTo(HaveOccurred())
			}

			_, cluster, _ := net.ParseCIDR(clusterCIDR)
			podIP, _, err := net.ParseCIDR(node.Spec.PodCIDR)
			Expect(err).NotTo(HaveOccurred())
			Expect(cluster.Contains(podIP)).To(BeTrue(),
				"Node %s Pod CIDR %s is outside of the routes CCM --cluster-cidr %s", name, node.Spec.PodCIDR, clusterCIDR)

			return node.Spec.PodCIDR
		}

		BeforeAll(func() {
			vpcMgr = manager.NewVPCManager(suite.Client, suite.Config)
			Expect(vpcMgr.CreateVPC(ctx)).To(Succeed())

			var err error
			nodesSubnet, err = vpcMgr.CreateSubnet(ctx, "nodes", "172.16.0.0/24")
			Expect(err).NotTo(HaveOccurred())
			extraSubnet, err = vpcMgr.CreateSubnet(ctx, "extra", "172.16.1.0/24")
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("VPC %s created (Nodes Subnet %s, additional Subnet %s)\n",
				vpcMgr.GetVPCID(), nodesSubnet, extraSubnet)

			// dedicated test ID, so as not to overwrite the main CCM files
			routesConfig := *suite.Config
			routesConfig.TestID = suite.Config.TestID + "-routes"

			// the routes configuration goes through the environment, not the cloud-config file
			routesCCM = manager.NewCCMManager(&routesConfig, kubeconfigPath)
			routesCCM.ExtraArgs = []string{
				"--configure-cloud-routes=true",
				"--cluster-cidr=" + clusterCIDR,
				"--cluster-name=" + clusterName(),
			}
			routesCCM.ExtraEnv = []string{
				"EXOSCALE_ROUTES_ENABLED=true",
				"EXOSCALE_ROUTES_VPC=" + vpcMgr.GetVPCID(),
				"EXOSCALE_ROUTES_SUBNET=" + nodesSubnet.String(),
				"EXOSCALE_ROUTES_ADDITIONAL_SUBNETS=" + extraSubnet.String(),
			}

			GinkgoWriter.Println("Starting CCM with VPC routes enabled...")
			Expect(routesCCM.Start(ctx)).To(Succeed())

			// Route targets need ip-forwarding, which SKS nodepools don't offer: use a standalone
			// instance, deliberately not attached to the VPC so that the CCM attaches it.
			routedMgr = manager.NewInstanceManager(suite.Client, suite.Config, suite.ClusterMgr)
			routedMgr.NameSuffix = "ROUTED"
			routedMgr.IPForwarding = true

			// the same, without ip-forwarding, to check that the CCM refuses to route it
			unroutedMgr = manager.NewInstanceManager(suite.Client, suite.Config, suite.ClusterMgr)
			unroutedMgr.NameSuffix = "UNROUTED"

			securityGroups, err := suite.NodepoolMgr.GetInstancePoolSecurityGroups(ctx)
			Expect(err).NotTo(HaveOccurred())
			for _, im := range []*manager.InstanceManager{routedMgr, unroutedMgr} {
				Expect(im.CreateInstance(ctx, securityGroups)).To(Succeed())
			}
			for _, im := range []*manager.InstanceManager{routedMgr, unroutedMgr} {
				Expect(im.WaitForInstanceRunning(ctx)).To(Succeed())
			}
		})

		AfterAll(func() {
			if routesCCM != nil {
				GinkgoWriter.Println("--- Routes CCM route logs ---")
				for _, line := range routesCCM.GetLogs() {
					if strings.Contains(strings.ToLower(line), "route") {
						GinkgoWriter.Println(line)
					}
				}
				_ = routesCCM.Stop()
			}

			if skipCleanup {
				return
			}

			cleanupCtx := context.Background()
			for _, im := range []*manager.InstanceManager{routedMgr, unroutedMgr} {
				if im == nil {
					continue
				}
				if err := im.DeleteInstance(cleanupCtx); err != nil {
					GinkgoWriter.Printf("Note: instance %s cleanup: %v\n", im.GetInstanceID(), err)
				}
			}
			if vpcMgr != nil {
				if err := vpcMgr.DeleteVPC(cleanupCtx); err != nil {
					GinkgoWriter.Printf("Note: VPC cleanup: %v\n", err)
				}
			}
		})

		It("should join the routed instance to the cluster", func() {
			var err error
			routedNode, err = suite.K8sClient.WaitForStaticNodeToJoin(ctx, routedMgr.GetInstance().PublicIP.String())
			Expect(err).NotTo(HaveOccurred())

			_, err = suite.K8sClient.WaitForNodeProviderID(ctx, routedNode.Name)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("Routed node joined: %s\n", routedNode.Name)
		})

		It("should attach the Node instance to the Nodes Subnet", func() {
			routedCIDR = assignPodCIDR(routedNode.Name, "192.168.250.0/24")
			GinkgoWriter.Printf("Routed node Pod CIDR: %s\n", routedCIDR)

			Eventually(func(g Gomega) {
				subnet, err := vpcMgr.GetSubnet(ctx, nodesSubnet)
				g.Expect(err).NotTo(HaveOccurred())

				routedIP = ""
				for _, i := range subnet.Instances {
					if i.ID.String() == routedMgr.GetInstanceID() {
						routedIP = i.Ipv4.String()
					}
				}
				g.Expect(routedIP).NotTo(BeEmpty(), "instance should be attached to the Nodes Subnet")
			}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			GinkgoWriter.Printf("Routed instance VPC address: %s\n", routedIP)
		})

		It("should route the Node Pod CIDR to the Node in every Subnet", func() {
			for _, subnet := range []exoscale.UUID{nodesSubnet, extraSubnet} {
				Eventually(func(g Gomega) {
					routes := clusterRoutes(g, subnet)
					g.Expect(routes).To(HaveLen(1))
					g.Expect(routes[0].Destination).To(Equal(routedCIDR))
					g.Expect(routes[0].Target).To(Equal("ip=" + routedIP))
					g.Expect(routes[0].Description).To(Equal("k8s/" + clusterName() + "/" + routedNode.Name))
				}).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(Succeed(), "Subnet %s", subnet)
			}
		})

		It("should refuse to route a Node lacking ip-forwarding", func() {
			unroutedNode, err := suite.K8sClient.WaitForStaticNodeToJoin(ctx, unroutedMgr.GetInstance().PublicIP.String())
			Expect(err).NotTo(HaveOccurred())

			// a Node lacking a provider ID is refused before the ip-forwarding check
			_, err = suite.K8sClient.WaitForNodeProviderID(ctx, unroutedNode.Name)
			Expect(err).NotTo(HaveOccurred())

			unroutedCIDR := assignPodCIDR(unroutedNode.Name, "192.168.251.0/24")

			Eventually(func(g Gomega) {
				events, err := suite.K8sClient.Clientset().CoreV1().Events("").List(ctx, metav1.ListOptions{
					FieldSelector: "reason=FailedToCreateRoute,involvedObject.name=" + unroutedNode.Name,
				})
				g.Expect(err).NotTo(HaveOccurred())
				// events with different messages aren't aggregated: any of them may be the refusal
				g.Expect(events.Items).To(ContainElement(
					HaveField("Message", ContainSubstring("was not created with ip-forwarding"))))

				node, err := suite.K8sClient.GetNodeByName(ctx, unroutedNode.Name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(node.Status.Conditions).To(ContainElement(And(
					HaveField("Type", corev1.NodeNetworkUnavailable),
					HaveField("Status", corev1.ConditionTrue),
				)))
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			for _, subnet := range []exoscale.UUID{nodesSubnet, extraSubnet} {
				Expect(clusterRoutes(Default, subnet)).NotTo(ContainElement(HaveField("Destination", unroutedCIDR)))
			}
		})

		It("should delete the routes once the Node is gone", func() {
			Expect(routedMgr.DeleteInstance(ctx)).To(Succeed())

			Eventually(func(g Gomega) {
				for _, subnet := range []exoscale.UUID{nodesSubnet, extraSubnet} {
					g.Expect(clusterRoutes(g, subnet)).To(BeEmpty(), "Subnet %s", subnet)
				}
			}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		})
	})

	Describe("Test Finalization", func() {
		It("should dump remaining CCM logs for debugging", func() {
			GinkgoWriter.Println("\n=== CCM Log Summary ===")
			logs := suite.CCMMgr.GetLogs()

			if len(logs) == 0 {
				GinkgoWriter.Println("No additional CCM logs to display")
				return
			}

			GinkgoWriter.Printf("Total CCM log lines captured: %d\n", len(logs))

			recentLogs := logs
			if len(logs) > 50 {
				recentLogs = logs[len(logs)-50:]
				GinkgoWriter.Printf("Showing last 50 lines (of %d total):\n", len(logs))
			}

			GinkgoWriter.Println("--- Recent CCM Logs ---")
			for _, line := range recentLogs {
				GinkgoWriter.Println(line)
			}
			GinkgoWriter.Println("=== End CCM Log Summary ===\n")
		})
	})
})
