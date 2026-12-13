# Crucible IAP — Runner Image
# Ephemeral container that executes infrastructure runs.
# Launched by the worker dispatcher with --read-only, --no-new-privileges, tmpfs /workspace.

FROM alpine:3.21@sha256:22e0ec13c0db6b3e1ba3280e831fc50ba7bffe58e81f31670a64b1afede247bc

# The worker refuses a default runner image below this contract; bump it when the
# worker needs a newer entrypoint (api/internal/runner MinRunnerContract).
LABEL io.crucible.runner-contract="2"

# Every downloaded binary is pinned by SHA-256 (amd64 only; the image is amd64-only).
# To bump a tool: take the hash from the vendor's published sums file AND from an
# independent `sha256sum` of the download, then update the version and pin together.
# A version bumped without its pin fails the build at `sha256sum -c`.
# Node.js and npm come from signed apk packages below, not from a download.
ARG OPENTOFU_VERSION=1.9.0
ARG OPENTOFU_SHA256_AMD64=638dd3fb9ecfa6fd9f54a0024b195b12b407c51ccee6f83b18a75a8be79f8214
ARG TERRAFORM_VERSION=1.10.5
ARG TERRAFORM_SHA256_AMD64=0566a24f5332098b15716ebc394be503f4094acba5ba529bf5eb0698ed5e2a90
ARG TERRAGRUNT_VERSION=0.72.1
ARG TERRAGRUNT_SHA256_AMD64=870fe8de2f05579836ab411890130d848bf4e0d58d45b7128842fb3f77567c9a
ARG ANSIBLE_VERSION=12.3.0
ARG PULUMI_VERSION=3.154.0
ARG PULUMI_SHA256_AMD64=39235bd061997e502eae88d7e003ed9a4ada18cc0211967ef751e083f1195fee
ARG INFRACOST_VERSION=0.10.40
ARG INFRACOST_SHA256_AMD64=892fc4997548ce91a135655ced65c7890139bd9c8a17ff2421e9f3f731abbd8e

# Install runtime dependencies
RUN apk add --no-cache \
    bash \
    ca-certificates \
    curl \
    git \
    jq \
    nodejs \
    npm \
    python3 \
    py3-pip \
    openssh-client \
    unzip \
    && rm -rf /var/cache/apk/*

# Install OpenTofu (download, verify, then extract)
RUN curl -fsSL "https://github.com/opentofu/opentofu/releases/download/v${OPENTOFU_VERSION}/tofu_${OPENTOFU_VERSION}_linux_amd64.zip" \
    -o /tmp/tofu.zip \
    && echo "${OPENTOFU_SHA256_AMD64}  /tmp/tofu.zip" | sha256sum -c - \
    && unzip /tmp/tofu.zip -d /usr/local/bin/ tofu \
    && rm /tmp/tofu.zip \
    && chmod +x /usr/local/bin/tofu

# Install Terraform (optional; prefer OpenTofu)
RUN curl -fsSL "https://releases.hashicorp.com/terraform/${TERRAFORM_VERSION}/terraform_${TERRAFORM_VERSION}_linux_amd64.zip" \
    -o /tmp/tf.zip \
    && echo "${TERRAFORM_SHA256_AMD64}  /tmp/tf.zip" | sha256sum -c - \
    && unzip /tmp/tf.zip -d /usr/local/bin/ terraform \
    && rm /tmp/tf.zip \
    && chmod +x /usr/local/bin/terraform

# Install Terragrunt (the default for Terragrunt stacks with no tool_version)
RUN curl -fsSL "https://github.com/gruntwork-io/terragrunt/releases/download/v${TERRAGRUNT_VERSION}/terragrunt_linux_amd64" \
    -o /tmp/terragrunt \
    && echo "${TERRAGRUNT_SHA256_AMD64}  /tmp/terragrunt" | sha256sum -c - \
    && install -m 0755 /tmp/terragrunt /usr/local/bin/terragrunt \
    && rm /tmp/terragrunt

# Install Ansible from a hash-locked requirements file (SEC-05, D-09). The
# `ansible==` pin in requirements-ansible.txt must equal ANSIBLE_VERSION above;
# runner/tests/ansible_lock_test.sh fails when they drift.
COPY requirements-ansible.txt /tmp/requirements-ansible.txt
RUN pip3 install --no-cache-dir --break-system-packages --require-hashes --only-binary=:all: \
        -r /tmp/requirements-ansible.txt \
    && rm /tmp/requirements-ansible.txt

# Install Pulumi CLI and the language hosts for supported runtimes
RUN curl -fsSL "https://github.com/pulumi/pulumi/releases/download/v${PULUMI_VERSION}/pulumi-v${PULUMI_VERSION}-linux-x64.tar.gz" \
    -o /tmp/pulumi.tar.gz \
    && echo "${PULUMI_SHA256_AMD64}  /tmp/pulumi.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/pulumi.tar.gz --strip-components=1 -C /usr/local/bin/ \
        pulumi/pulumi pulumi/pulumi-language-yaml pulumi/pulumi-language-nodejs \
        pulumi/pulumi-language-python pulumi/pulumi-language-python-exec \
    && rm /tmp/pulumi.tar.gz

# Install Infracost
RUN curl -fsSL "https://github.com/infracost/infracost/releases/download/v${INFRACOST_VERSION}/infracost-linux-amd64.tar.gz" \
    -o /tmp/infracost.tar.gz \
    && echo "${INFRACOST_SHA256_AMD64}  /tmp/infracost.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/infracost.tar.gz -C /usr/local/bin/ \
    && rm /tmp/infracost.tar.gz \
    && mv /usr/local/bin/infracost-linux-amd64 /usr/local/bin/infracost \
    && chmod +x /usr/local/bin/infracost

# Record the baked versions in one root-owned file. The entrypoint reads it to
# decide whether a stack's tool_version needs a verified download, so the
# entrypoint holds no second copy of any version.
RUN mkdir -p /usr/local/share/crucible \
    && printf '%s\n' \
        "opentofu=${OPENTOFU_VERSION}" \
        "terraform=${TERRAFORM_VERSION}" \
        "terragrunt=${TERRAGRUNT_VERSION}" \
        "pulumi=${PULUMI_VERSION}" \
        "infracost=${INFRACOST_VERSION}" \
        "ansible=${ANSIBLE_VERSION}" \
        > /usr/local/share/crucible/baked-versions \
    && chmod 0644 /usr/local/share/crucible/baked-versions

# Non-root user for running jobs
RUN addgroup -S runner && adduser -S -G runner runner

# /workspace is mounted as tmpfs by the dispatcher — ephemeral RAM disk
RUN mkdir -p /workspace && chown runner:runner /workspace

# Copy entrypoint
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod +x /usr/local/bin/entrypoint.sh

USER runner
WORKDIR /workspace

# Verify the entrypoint is reachable and the bash runtime is intact.
# Interval is long because runners are ephemeral — this is a last-resort
# liveness check, not a readiness probe.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=1 \
  CMD bash -c "test -x /usr/local/bin/entrypoint.sh"

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
