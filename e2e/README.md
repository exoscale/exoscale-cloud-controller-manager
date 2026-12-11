# Exoscale CCM E2E Tests

End-to-end tests for the Exoscale Cloud Controller Manager using Ginkgo framework.

## Prerequisites

- Exoscale API credentials (key and secret)
- Go 1.25+ with Ginkgo CLI installed

## Installation

Install the Ginkgo CLI:

```bash
go install github.com/onsi/ginkgo/v2/ginkgo@latest
```

## Running Tests

### Pretty Output (Recommended) 🎨

Run with Ginkgo CLI for beautiful, colored output:

```bash
# Run all tests with verbose output
~/go/bin/ginkgo -v

# Run with progress indicators
~/go/bin/ginkgo -v --progress

# Run specific tests by filtering
~/go/bin/ginkgo -v --focus="Network Load Balancers"

# Show what tests will run without executing them
~/go/bin/ginkgo --dry-run -v
```

### Standard Go Test

```bash
# Basic run
go test -v

# With timeout
go test -v -timeout 30m

# Skip cleanup for debugging
E2E_SKIP_CLEANUP=1 go test -v
```

## Environment Variables

| Variable              | Required |   Default  |
|-----------------------|----------|------------|
| `EXOSCALE_API_KEY`    | Yes      | -          |
| `EXOSCALE_API_SECRET` | Yes      | -          |
| `EXOSCALE_ZONE`       | No       | `ch-gva-2` |
| `KUBERNETES_VERSION`  | No       | latest     |
| `E2E_SKIP_CLEANUP`    | No       | -          |

## Test Organization

The test suite is organized hierarchically:

```
Exoscale Cloud Controller Manager
├── Infrastructure Setup
│   ├── SKS cluster creation
│   ├── Nodepool creation
│   ├── Static instance creation
│   └── Kubernetes client initialization
├── Kubernetes State
│   ├── Nodes availability
│   └── Node CSRs
├── Static Instance
│   ├── Running state
│   ├── Public IP
│   ├── Bootstrap token
│   └── Cluster join
│       ├── Provider ID
│       └── IP addresses
├── Cloud Controller Manager
│   ├── CSR approval for valid nodes
│   ├── CSR rejection for invalid IPv4 addresses
│   ├── CSR rejection for invalid IPv6 addresses
│   ├── Node initialization logging
│   ├── Credentials reload (rejected by the API)
│   ├── Malformed credentials kept out
│   ├── Credentials reload (valid)
│   └── Finalization (dump logs)
├── Kubernetes Nodes
│   └── Provider IDs and metadata
├── Network Load Balancers
│   ├── Simple LoadBalancer Service
│   ├── NGINX Ingress Controller
│   ├── Ingress with Hello App
│   ├── UDP Echo Service with External NLB
│   └── Dual-stack NLB (hostNetwork)
│       ├── IPv4 and IPv6 addresses in the Service status
│       ├── IPv6 NLB targeting the hostNetwork port
│       ├── Healthy IPv6 backends
│       ├── HTTP over IPv4
│       ├── HTTP over IPv6 (skipped without IPv6 on the test runner)
│       ├── NLB address family conflict
│       └── Release of the IPv6 NLB when going back to IPv4
├── Nodepool Scaling
│   ├── Scale Up
│   │   ├── Node count increase
│   │   ├── CSR approval for new nodes
│   │   ├── Node metadata
│   │   └── LoadBalancer maintenance
│   └── Scale Down
│       └── Node count decrease
├── Controller Gating
│   └── Cloud node controller skipped when instances are disabled
└── VPC Routes (configured through the EXOSCALE_ROUTES_* environment variables)
    ├── Routed instance (ip-forwarding) joining the cluster
    ├── Node instance attached to the Nodes Subnet
    ├── Pod CIDR route in the Nodes and additional Subnets
    ├── Route refused for a Node lacking ip-forwarding
    └── Routes deleted once the Node is gone
```

The VPC Routes tests create their own VPC and two standalone instances, one
with `ip-forwarding` (SKS nodepools can't be) and one without. SKS allocates the Node Pod CIDRs
from `192.168.0.0/16`, the CCM `--cluster-cidr`. Only the control plane is checked: the cluster
uses Calico, so the Pod traffic itself still goes through the overlay.

The nodepool is created dual-stack (public IPv4 and IPv6 addresses), as the
dual-stack NLB tests require it. GitHub-hosted runners have no IPv6
connectivity: there, the IPv6 data path is only checked through the NLB health
checks, and the HTTP over IPv6 test is skipped.

## Ginkgo Features

### Focus Tests

Run specific tests using labels or regex:

```bash
# Run only scaling tests
~/go/bin/ginkgo -v --focus="Nodepool Scaling"

# Run only NLB tests
~/go/bin/ginkgo -v --focus="Network Load Balancers"

# Skip certain tests
~/go/bin/ginkgo -v --skip="Scale Down"

# Run only CCM tests
~/go/bin/ginkgo -v --focus="Cloud Controller Manager"
```

### Generate Reports

```bash
# Generate JUnit XML report (for CI)
~/go/bin/ginkgo -v --junit-report=junit.xml

# Generate JSON report
~/go/bin/ginkgo -v --json-report=report.json
```

## Debugging

To keep resources for manual inspection:

```bash
E2E_SKIP_CLEANUP=1 ~/go/bin/ginkgo -v --focus="Static Instance"
```

This will leave the cluster, nodes, and resources running so you can inspect them.
