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

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openshift-hyperfleet/hyperfleet-operator/test/utils"
)

func (f *postgresFixture) createTLSFixture(dns []string) []byte {
	ca, cert, key, err := generateMetricsServingCertificate(dns, postgresTLSSecretName+" CA")
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	err = f.createSecret(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: postgresTLSSecretName},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: cert, corev1.TLSPrivateKeyKey: key},
	}, &f.tlsUID)
	ExpectWithOffset(1, err).To(Succeed())
	return ca
}

func provisionDesireStore() {
	// The API role is neither superuser nor database owner, so PUBLIC revocation
	// exercises the documented grants rather than PostgreSQL's owner bypass.
	cmd := exec.Command("kubectl", "exec", "-i", "deployment/"+postgresOperandName, "-n", namespace, "-c", "postgresql",
		"--", "psql", "-v", "ON_ERROR_STOP=1", "-U", "hyperfleet", "-d", "hyperfleet")
	cmd.Stdin = strings.NewReader(`CREATE ROLE hyperfleet_api LOGIN PASSWORD 'hyperfleet_api'
NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT;
GRANT USAGE, CREATE ON SCHEMA public TO hyperfleet_api;
`)
	_, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	dir, err := utils.GetProjectDir()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	doc, err := os.ReadFile(filepath.Join(dir, "docs/database-provisioning.md"))
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	_, sql, ok := strings.Cut(string(doc), "```sql\n")
	ExpectWithOffset(1, ok).To(BeTrue())
	sql, _, ok = strings.Cut(sql, "\n```")
	ExpectWithOffset(1, ok).To(BeTrue())
	sql = strings.ReplaceAll(sql, `\prompt 'API role: ' api_role`, `\set api_role 'hyperfleet_api'`)
	sql = strings.ReplaceAll(sql, `\prompt 'Migration password: ' migrate_password`,
		`\set migrate_password 'desire_store_migrate'`)
	sql = strings.ReplaceAll(sql, `\prompt 'Runtime password: ' app_password`, `\set app_password 'desire_store_app'`)
	cmd = exec.Command("kubectl", "exec", "-i", "deployment/"+postgresOperandName, "-n", namespace, "-c", "postgresql",
		"--", "psql", "-v", "ON_ERROR_STOP=1", "-U", "hyperfleet", "-d", "postgres")
	cmd.Stdin = strings.NewReader(sql + "\n")
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())

	cmd = exec.Command("kubectl", "exec", "deployment/"+postgresOperandName, "-n", namespace, "-c", "postgresql",
		"--", "psql", "-v", "ON_ERROR_STOP=1", "-U", "hyperfleet", "-d", "desire_store", "-Atc",
		"SELECT pg_get_userbyid(nspowner), has_schema_privilege('desire_store_app', 'desire_store', 'USAGE'), "+
			"has_database_privilege('desire_store_app', 'desire_store', 'CONNECT'), "+
			"has_database_privilege('desire_store_app', 'hyperfleet', 'CONNECT'), "+
			"has_database_privilege('desire_store_app', 'hyperfleet', 'TEMPORARY'), "+
			"has_database_privilege('hyperfleet_api', 'hyperfleet', 'CONNECT'), "+
			"has_database_privilege('hyperfleet_api', 'hyperfleet', 'TEMPORARY') "+
			"FROM pg_namespace WHERE nspname = 'desire_store'")
	output, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, strings.TrimSpace(output)).To(Equal("desire_store_migrate|t|t|f|f|t|t"))

	connect := func(database string) (string, error) {
		cmd := exec.Command("kubectl", "exec", "-i", "deployment/"+postgresOperandName, "-n", namespace, "-c", "postgresql",
			"--", "sh", "-s")
		cmd.Stdin = strings.NewReader("PGPASSWORD=desire_store_app PGSSLMODE=require psql -h 127.0.0.1 " +
			"-U desire_store_app -d " + database + " -Atc 'SELECT current_user'\n")
		return utils.Run(cmd)
	}
	output, err = connect("desire_store")
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, strings.TrimSpace(output)).To(Equal("desire_store_app"))
	output, err = connect("hyperfleet")
	ExpectWithOffset(1, err).To(HaveOccurred())
	ExpectWithOffset(1, output).To(ContainSubstring("permission denied for database"))
}

func (f *postgresFixture) createDatabaseSecret(ca []byte) {
	err := f.createSecret(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: postgresSecretName},
		Data: map[string][]byte{
			"db.host": []byte(postgresOperandName), "db.port": []byte("5432"),
			"db.name": []byte("hyperfleet"), "db.user": []byte("hyperfleet_api"),
			"db.password": []byte("hyperfleet_api"), "db.ca.crt": ca,
		},
	}, &f.databaseUID)
	ExpectWithOffset(1, err).To(Succeed())
}
