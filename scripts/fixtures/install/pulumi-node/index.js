const pulumi = require("@pulumi/pulumi");

class InstallSmoke extends pulumi.ComponentResource {
  constructor(name) {
    super("crucible:install:Smoke", name, {}, { isComponent: true });
    this.marker = pulumi.output("crucible-install-smoke");
    this.registerOutputs({ marker: this.marker });
  }
}

const smoke = new InstallSmoke("install-smoke");
exports.marker = smoke.marker;
