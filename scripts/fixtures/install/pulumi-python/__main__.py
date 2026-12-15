import pulumi

class InstallSmoke(pulumi.ComponentResource):
    def __init__(self, name: str):
        super().__init__("crucible:install:Smoke", name, None, pulumi.ResourceOptions())
        self.marker = pulumi.Output.from_input("crucible-install-smoke")
        self.register_outputs({"marker": self.marker})

smoke = InstallSmoke("install-smoke")
pulumi.export("marker", smoke.marker)
