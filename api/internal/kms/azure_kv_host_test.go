// SPDX-License-Identifier: AGPL-3.0-or-later
package kms

import "testing"

// The key URL receives the server's Azure token and the vault master key, so it
// must name an Azure Key Vault and nothing else.
func TestAzureKeyURLRestrictedToKeyVault(t *testing.T) {
	for _, name := range []string{"TENANT_ID", "CLIENT_ID", "CLIENT_SECRET"} {
		t.Setenv("CRUCIBLE_KMS_AZURE_"+name, "synthetic")
	}
	for _, bad := range []string{
		"https://attacker.example.com/keys/k",
		"https://attacker.example.com/.vault.azure.net/keys/k",
		"https://x.vault.azure.net.attacker.example.com/keys/k",
		"https://x.vault.azure.net@attacker.example.com/keys/k",
		"https://x.vault.azure.net:8443/keys/k",
		"https://vault.azure.net/keys/k",
		"http://x.vault.azure.net/keys/k",
		"https://x.vault.azure.net/keys/k?a=b",
		"https://x.vault.azure.net/secrets/k",
	} {
		if _, err := newAzureKVProvider(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	p, err := newAzureKVProvider("https://My-Vault.vault.azure.net/keys/k/0123")
	if err != nil {
		t.Fatal(err)
	}
	if p.client.CheckRedirect == nil {
		t.Error("redirects are followed")
	}
}
