// Package ssh provides SSH utilities: direct/two-hop connections, known hosts management, and remote file operations.
package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	e2e "k8s.io/kubernetes/test/e2e/framework"
)

// SSHConfig contains configuration for SSH connections.
type SSHConfig struct {
	IP             string
	User           string
	PrivateKeyPath string
}

// Max bytes of command output to log; longer output is truncated to keep logs readable (e.g. avoid full "pcs status xml" dumps).
const maxLogOutputBytes = 1024

// truncateForLog returns s truncated to at most maxBytes, never cutting a multi-byte UTF-8 rune,
// and the total byte length of s. So the returned string is always valid UTF-8.
func truncateForLog(s string, maxBytes int) (truncated string, totalBytes int) {
	totalBytes = len(s)
	if totalBytes <= maxBytes {
		return s, totalBytes
	}
	end := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		// Only treat invalid UTF-8 as a stop (RuneError with size 1). A valid U+FFFD rune uses size > 1.
		if r == utf8.RuneError && size == 1 {
			break
		}
		if end+size > maxBytes {
			break
		}
		end += size
		i += size
	}
	return s[:end], totalBytes
}

// SSH-related constants
const (
	// SSH command patterns
	sshStrictHostKeyChecking = "StrictHostKeyChecking=no"
	sshConnectionOptions     = "-o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=10 -o ServerAliveCountMax=3"
	userKnownHostsFile       = "UserKnownHostsFile"
	sshKeyscanCommand        = "ssh-keyscan"
	sshConnectivityTest      = "echo 'SSH connectivity test successful'"

	// File paths
	knownHostsTempPrefix = "known_hosts_" // Prefix for temporary known_hosts files
	remoteInfix          = "remote_"      // Infix for remote known_hosts files
)

// SSH subprocesses default to two minutes; a supplied context's deadline overrides it.
func sshCommandContext(contexts []context.Context) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, 2*time.Minute)
}

// PrepareLocalKnownHostsFile creates a temporary known_hosts file and scans the SSH host key.
//
//	knownHostsPath, err := PrepareLocalKnownHostsFile(sshConfig)
func PrepareLocalKnownHostsFile(sshConfig *SSHConfig, contexts ...context.Context) (string, error) {
	ctx, cancel := sshCommandContext(contexts)
	defer cancel()
	e2e.Logf("Preparing local known_hosts file for %q", sshConfig.IP)

	// Create a temporary known hosts file
	tempFile, err := os.CreateTemp("", knownHostsTempPrefix+"*")
	if err != nil {
		e2e.Logf("ERROR: Failed to create temporary known_hosts file: %v", err)
		return "", err
	}

	knownHostsPath := tempFile.Name()
	tempFile.Close()

	// Use ssh-keyscan to get the host key and add it to our known hosts file
	keyscanCmd := exec.CommandContext(ctx, sshKeyscanCommand, "-H", sshConfig.IP)
	keyscanCmd.WaitDelay = 5 * time.Second
	keyscanOutput, err := keyscanCmd.Output()
	err = errors.Join(err, ctx.Err())
	if err != nil {
		e2e.Logf("ERROR: Failed to scan host key for host %s: %v", sshConfig.IP, err)
		return "", err
	}

	// Write the host key to our known hosts file with secure permissions (0600)
	err = os.WriteFile(knownHostsPath, []byte(keyscanOutput), 0600)
	if err != nil {
		e2e.Logf("ERROR: Failed to write known_hosts file: %v", err)
		return "", err
	}

	e2e.Logf("Successfully created local known_hosts file: %q", knownHostsPath)
	return knownHostsPath, nil
}

// PrepareRemoteKnownHostsFile creates a known_hosts file on the proxy node for two-hop SSH.
//
//	remoteKHPath, err := PrepareRemoteKnownHostsFile(nodeIP, proxySshConfig, localKHPath)
func PrepareRemoteKnownHostsFile(remoteNodeIP string, proxyNodeSSHConfig *SSHConfig, localKnownHostsPath string, contexts ...context.Context) (string, error) {
	e2e.Logf("Preparing remote known_hosts file on proxy node %q for remote node %q", proxyNodeSSHConfig.IP, remoteNodeIP)

	// Create a temporary known hosts file on the proxy node for the remote node
	knownHostsPath := fmt.Sprintf("/tmp/%s%s%s", knownHostsTempPrefix, remoteInfix, remoteNodeIP)

	// Use ssh-keyscan on the proxy node to get the remote node's host key and create the file
	// Capture stderr for logging instead of suppressing it
	keyscanCmd := fmt.Sprintf(`ssh-keyscan -H %s`, remoteNodeIP)
	keyscanOutput, stderr, err := ExecuteSSHCommand(keyscanCmd, proxyNodeSSHConfig, localKnownHostsPath, contexts...)
	if err != nil {
		e2e.Logf("ERROR: Failed to scan host key for remote node %s (stderr: %s): %v", remoteNodeIP, stderr, err)
		return "", err
	}

	// Log any warnings from ssh-keyscan
	if stderr != "" {
		e2e.Logf("ssh-keyscan warnings for %s: %s", remoteNodeIP, stderr)
	}

	// Create the known hosts file on the proxy node with secure permissions
	createKnownHostsCmd := fmt.Sprintf(`echo '%s' > %s && chmod 600 %s`, strings.TrimSpace(keyscanOutput), knownHostsPath, knownHostsPath)
	_, _, err = ExecuteSSHCommand(createKnownHostsCmd, proxyNodeSSHConfig, localKnownHostsPath, contexts...)
	if err != nil {
		e2e.Logf("ERROR: Failed to create known_hosts file on proxy node: %v", err)
		return "", err
	}

	e2e.Logf("Successfully created remote known_hosts file: %q", knownHostsPath)
	return knownHostsPath, nil
}

// ExecuteSSHCommand executes a command on a remote host via SSH.
//
//	stdout, stderr, err := ExecuteSSHCommand("ls /var/lib", sshConfig, knownHostsPath)
func ExecuteSSHCommand(command string, sshConfig *SSHConfig, knownHostsPath string, contexts ...context.Context) (string, string, error) {
	ctx, cancel := sshCommandContext(contexts)
	defer cancel()
	// Build the SSH command to run directly on the host
	sshArgs := append(strings.Fields(sshConnectionOptions), []string{
		"-i", sshConfig.PrivateKeyPath,
		"-o", sshStrictHostKeyChecking,
		"-o", fmt.Sprintf("%s=%s", userKnownHostsFile, knownHostsPath),
		fmt.Sprintf("%s@%s", sshConfig.User, sshConfig.IP),
		command,
	}...)

	// Log the SSH command being executed
	e2e.Logf("Executing SSH command on %q: ssh %s", sshConfig.IP, strings.Join(sshArgs, " "))

	// Execute SSH command directly on the host
	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	cmd.WaitDelay = 5 * time.Second

	// Capture stdout and stderr separately
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := errors.Join(cmd.Run(), ctx.Err())

	// Log the output for debugging; long output is truncated at rune boundaries so the logged string stays valid UTF-8.
	if stdout.Len() > 0 {
		out := stdout.String()
		truncated, total := truncateForLog(out, maxLogOutputBytes)
		if total > maxLogOutputBytes {
			e2e.Logf("SSH stdout: %q ... (truncated, total %d bytes)", truncated, total)
		} else {
			e2e.Logf("SSH stdout: %q", truncated)
		}
	}
	if stderr.Len() > 0 {
		out := stderr.String()
		truncated, total := truncateForLog(out, maxLogOutputBytes)
		if total > maxLogOutputBytes {
			e2e.Logf("SSH stderr: %q ... (truncated, total %d bytes)", truncated, total)
		} else {
			e2e.Logf("SSH stderr: %q", truncated)
		}
	}

	// Only treat non-zero exit codes as errors
	// stderr may contain warnings or informational messages that don't indicate failure
	if err != nil {
		e2e.Logf("ERROR: SSH command failed on host %s (stderr: %s): %v", sshConfig.IP, stderr.String(), err)
		return stdout.String(), stderr.String(), fmt.Errorf("SSH command failed: %w, stderr: %q, stdout: %q", err, stderr.String(), stdout.String())
	}

	e2e.Logf("SSH command completed successfully on %q", sshConfig.IP)
	return stdout.String(), stderr.String(), nil
}

// ExecuteRemoteSSHCommand executes a command via two-hop SSH (local → hypervisor → node).
//
//	stdout, stderr, err := ExecuteRemoteSSHCommand(nodeIP, "systemctl status etcd", sshConfig, localKH, remoteKH)
func ExecuteRemoteSSHCommand(remoteNodeIP, command string, sshConfig *SSHConfig, localKnownHostsPath, remoteKnownHostsPath string, contexts ...context.Context) (string, string, error) {
	// Build the nested SSH command that will be executed on the hypervisor to reach the node
	// This creates: ssh -i key -o options -o UserKnownHostsFile=<remote> core@remoteNodeIP 'command'
	nestedSSHCommand := fmt.Sprintf("ssh %s -o %s -o %s=%s core@%s '%s'",
		sshConnectionOptions,
		sshStrictHostKeyChecking,
		userKnownHostsFile,
		remoteKnownHostsPath,
		remoteNodeIP,
		strings.ReplaceAll(command, "'", "'\\''"), // Escape single quotes in the command
	)

	// Log the full two-hop SSH command being executed
	e2e.Logf("Executing two-hop SSH command to node %q via hypervisor %q", remoteNodeIP, sshConfig.IP)

	// Execute the nested SSH command on the hypervisor (which will SSH to the node)
	stdout, stderr, err := ExecuteSSHCommand(nestedSSHCommand, sshConfig, localKnownHostsPath, contexts...)
	if err != nil {
		e2e.Logf("ERROR: Remote SSH command to node %s failed (stderr: %s, stdout: %s): %v", remoteNodeIP, stderr, stdout, err)
	} else {
		e2e.Logf("Successfully executed command on remote node %q", remoteNodeIP)
	}

	return stdout, stderr, err
}

// CleanupRemoteKnownHostsFile removes the temporary known_hosts file from the proxy node.
//
//	err := CleanupRemoteKnownHostsFile(sshConfig, localKH, remoteKH)
func CleanupRemoteKnownHostsFile(sshConfig *SSHConfig, localKnownHostsPath string, remoteKnownHostsPath string, contexts ...context.Context) error {
	// Clean up the known hosts file on the proxy node (while we still have connectivity)
	if remoteKnownHostsPath == "" {
		e2e.Logf("No remote known_hosts file to clean up")
		return nil
	}

	e2e.Logf("Cleaning up remote known_hosts file: %q", remoteKnownHostsPath)

	// Clean up the known hosts file on the proxy node
	_, _, err := ExecuteSSHCommand(fmt.Sprintf("rm -f %s", remoteKnownHostsPath), sshConfig, localKnownHostsPath, contexts...)
	if err != nil {
		e2e.Logf("WARNING: Failed to clean up remote known_hosts file: %v", err)
		return err
	}

	e2e.Logf("Successfully cleaned up remote known_hosts file")
	return nil
}

// CleanupLocalKnownHostsFile removes the temporary local known hosts file.
//
//	err := CleanupLocalKnownHostsFile(sshConfig, knownHostsPath)
func CleanupLocalKnownHostsFile(sshConfig *SSHConfig, knownHostsPath string) error {
	// Clean up the local known hosts file
	if knownHostsPath == "" {
		e2e.Logf("No local known_hosts file to clean up")
		return nil
	}

	e2e.Logf("Cleaning up local known_hosts file: %q", knownHostsPath)

	err := os.Remove(knownHostsPath)
	if err != nil {
		e2e.Logf("WARNING: Failed to clean up local known_hosts file: %v", err)
		return err
	}

	e2e.Logf("Successfully cleaned up local known_hosts file")
	return nil
}

// VerifyConnectivity tests SSH connectivity by executing a simple echo command.
//
//	stdout, stderr, err := VerifyConnectivity(sshConfig, knownHostsPath)
func VerifyConnectivity(sshConfig *SSHConfig, knownHostsPath string) (string, string, error) {
	return ExecuteSSHCommand(sshConnectivityTest, sshConfig, knownHostsPath)
}

// CreateRemoteFile creates a file on a remote host via SSH using base64 encoding for security.
//
//	err := CreateRemoteFile("/tmp/config.xml", xmlContent, SecureFileMode, sshConfig, knownHostsPath)
func CreateRemoteFile(filepath, content string, mode os.FileMode, sshConfig *SSHConfig, knownHostsPath string) error {
	// Base64-encode content to avoid any shell interpretation
	encodedContent := base64.StdEncoding.EncodeToString([]byte(content))

	// Validate filepath doesn't contain directory traversal
	if strings.Contains(filepath, "..") {
		return fmt.Errorf("filepath contains directory traversal: %s", filepath)
	}

	// Use printf with base64 decoding to safely write the file
	// This avoids any issues with special characters in the content
	createCommand := fmt.Sprintf(`printf '%%s' '%s' | base64 -d > %s && chmod %o %s`,
		encodedContent, filepath, mode, filepath)

	_, _, err := ExecuteSSHCommand(createCommand, sshConfig, knownHostsPath)
	if err != nil {
		return fmt.Errorf("failed to create remote file %s: %w", filepath, err)
	}

	e2e.Logf("Successfully created remote file: %s with mode %o", filepath, mode)
	return nil
}

// CreateRemoteTempFile creates a temporary file in /tmp on a remote host via SSH.
//
//	tmpPath, err := CreateRemoteTempFile("master-0.xml", xmlContent, SecureFileMode, sshConfig, knownHostsPath)
func CreateRemoteTempFile(filename, content string, mode os.FileMode, sshConfig *SSHConfig, knownHostsPath string) (string, error) {
	remotePath := fmt.Sprintf("/tmp/%s", filename)

	if err := CreateRemoteFile(remotePath, content, mode, sshConfig, knownHostsPath); err != nil {
		return "", fmt.Errorf("failed to create remote temp file %s: %w", remotePath, err)
	}

	e2e.Logf("Created remote temporary file: %s", remotePath)
	return remotePath, nil
}

// DeleteRemoteTempFile removes a temporary file from a remote host via SSH.
//
//	defer DeleteRemoteTempFile(tmpPath, sshConfig, knownHostsPath)
func DeleteRemoteTempFile(remotePath string, sshConfig *SSHConfig, knownHostsPath string) error {
	deleteCommand := fmt.Sprintf("rm -f %s", remotePath)

	_, stderr, err := ExecuteSSHCommand(deleteCommand, sshConfig, knownHostsPath)
	if err != nil {
		// Log warning but don't fail - cleanup is best-effort
		e2e.Logf("Warning: failed to delete remote temp file %s: %v (stderr: %s)", remotePath, err, stderr)
		return fmt.Errorf("failed to delete remote temp file %s: %w", remotePath, err)
	}

	e2e.Logf("Deleted remote temporary file: %s", remotePath)
	return nil
}
