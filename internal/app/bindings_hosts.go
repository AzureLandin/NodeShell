package app

import (
	"errors"
	"fmt"
	"os"

	"nodeshell/internal/apperror"
	"nodeshell/internal/credentials"
	"nodeshell/internal/hosts"
)

func boolPtr(b bool) *bool { return &b }

func logRollbackFailure(err error) {
	fmt.Fprintf(os.Stderr, "nodeshell: failed to restore previous credentials: %v\n", err)
}

func rollbackCredential(c *credentials.Store, hostID string, prev credentials.Secrets, prevFound bool, clearWhenMissing bool) {
	if prevFound {
		if err := c.Save(hostID, credentials.SavePatch{Password: &prev.Password, PrivateKey: &prev.PrivateKey}); err != nil {
			logRollbackFailure(err)
		}
		return
	}
	if clearWhenMissing {
		if err := c.Clear(hostID); err != nil {
			logRollbackFailure(err)
		}
	}
}

// HostsList returns all host configurations, normalising stale credentialsSaved
// flags when the OS keyring has no entry or a corrupt entry.
func (a *App) HostsList() ([]hosts.HostConfig, error) {
	a.mu.RLock()
	h := a.hosts
	creds := a.creds
	a.mu.RUnlock()
	if h == nil {
		return nil, errBackendNotInitialised
	}
	list, err := h.List()
	if err != nil {
		return nil, err
	}
	if creds == nil {
		return list, nil
	}
	for i := range list {
		if !list[i].CredentialsSaved {
			continue
		}
		_, found, err := creds.Get(list[i].Id)
		if err != nil {
			if !errors.Is(err, credentials.ErrCorrupt) {
				return nil, err
			}
			list[i].CredentialsSaved = false
			list[i].CredentialsPrompted = false
			continue
		}
		if !found {
			list[i].CredentialsSaved = false
			list[i].CredentialsPrompted = false
		}
	}
	return list, nil
}

// HostsCreate adds a host and returns it with its generated id.
func (a *App) HostsCreate(input hosts.HostInput) (hosts.HostConfig, error) {
	h, err := requireService(a, func() *hosts.Store { return a.hosts })
	if err != nil {
		return hosts.HostConfig{}, err
	}
	return h.Create(input)
}

// HostsUpdate applies patch to the host with the given id.
func (a *App) HostsUpdate(id string, patch hosts.Patch) (hosts.HostConfig, error) {
	h, err := requireService(a, func() *hosts.Store { return a.hosts })
	if err != nil {
		return hosts.HostConfig{}, err
	}
	return h.Update(id, patch)
}

// HostsRemove deletes the host with the given id and its keyring secrets.
func (a *App) HostsRemove(id string) error {
	a.mu.RLock()
	h := a.hosts
	creds := a.creds
	a.mu.RUnlock()
	if h == nil {
		return errBackendNotInitialised
	}
	if creds == nil {
		return h.Remove(id)
	}
	prev, prevFound, err := creds.Get(id)
	if err != nil {
		prevFound = false
	}
	if err := creds.Clear(id); err != nil {
		return err
	}
	if err := h.Remove(id); err != nil {
		rollbackCredential(creds, id, prev, prevFound, false)
		return err
	}
	return nil
}

// CredentialsIsAvailable reports whether the OS keyring is worth attempting.
func (a *App) CredentialsIsAvailable() (bool, error) {
	c, err := requireService(a, func() *credentials.Store { return a.creds })
	if err != nil {
		return false, err
	}
	return c.Available(), nil
}

// CredentialsSave stores secrets for the host in the OS keyring and marks the
// host saved.
func (a *App) CredentialsSave(hostId string, payload credentials.SavePayload) error {
	a.mu.RLock()
	c := a.creds
	h := a.hosts
	readKey := a.readKey
	a.mu.RUnlock()
	if c == nil || h == nil {
		return errBackendNotInitialised
	}
	if _, ok, err := h.GetByID(hostId); err != nil {
		return err
	} else if !ok {
		return &hosts.Error{Code: apperror.Unknown, Message: fmt.Sprintf("Host not found: %s", hostId)}
	}
	prev, prevFound, err := c.Get(hostId)
	if err != nil {
		return err
	}
	patch := credentials.SavePatch{}
	if payload.Password != nil && *payload.Password != "" {
		patch.Password = payload.Password
	}
	if payload.PrivateKeyPath != nil && *payload.PrivateKeyPath != "" {
		if readKey == nil {
			return errBackendNotInitialised
		}
		content, err := readKey(*payload.PrivateKeyPath)
		if err != nil {
			return err
		}
		patch.PrivateKey = &content
	}
	if err := c.Save(hostId, patch); err != nil {
		return err
	}
	if _, err := h.Update(hostId, hosts.Patch{CredentialsPrompted: boolPtr(true), CredentialsSaved: boolPtr(true)}); err != nil {
		rollbackCredential(c, hostId, prev, prevFound, true)
		return err
	}
	return nil
}

// CredentialsClear removes the host's keyring entry and persists credentialsSaved=false.
func (a *App) CredentialsClear(hostId string) error {
	a.mu.RLock()
	c := a.creds
	h := a.hosts
	a.mu.RUnlock()
	if c == nil || h == nil {
		return errBackendNotInitialised
	}
	prev, prevFound, err := c.Get(hostId)
	if err != nil {
		prevFound = false
	}
	if err := c.Clear(hostId); err != nil {
		return err
	}
	if _, err := h.Update(hostId, hosts.Patch{CredentialsSaved: boolPtr(false)}); err != nil {
		rollbackCredential(c, hostId, prev, prevFound, false)
		return err
	}
	return nil
}

// CredentialsMarkPrompted records that the user was asked about saving
// credentials.
func (a *App) CredentialsMarkPrompted(hostId string, saved bool) error {
	a.mu.RLock()
	c := a.creds
	h := a.hosts
	a.mu.RUnlock()
	if c == nil {
		return errBackendNotInitialised
	}
	if saved {
		_, found, err := c.Get(hostId)
		if err != nil {
			return err
		}
		saved = found
	}
	if h == nil {
		return errBackendNotInitialised
	}
	_, err := h.Update(hostId, hosts.Patch{CredentialsPrompted: boolPtr(true), CredentialsSaved: boolPtr(saved)})
	return err
}
