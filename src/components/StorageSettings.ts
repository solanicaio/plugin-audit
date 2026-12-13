import {
  Alert,
  Autocomplete,
  Box,
  Button,
  CircularProgress,
  FormControl,
  FormControlLabel,
  InputLabel,
  MenuItem,
  Paper,
  Radio,
  RadioGroup,
  Select,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import { PluginThemeProvider } from '@openeverest/plugin-theme';

import { React, cssNonce, h } from '../runtime';
import {
  fetchStorageSettings,
  saveStorageSettings,
  type StorageDriver,
  type StorageSettings,
  type StorageSource,
} from '../settings-data';

const instanceValue = (namespace: string, name: string) => `${namespace}/${name}`;

export const StorageSettingsPanel = (): any => {
  const [settings, setSettings] = React.useState<StorageSettings | null>(null);
  const [driver, setDriver] = React.useState<StorageDriver>('sqlite');
  const [source, setSource] = React.useState<StorageSource>('uri');
  const [uri, setURI] = React.useState('');
  const [secretName, setSecretName] = React.useState('');
  const [instance, setInstance] = React.useState('');
  const [loading, setLoading] = React.useState(true);
  const [saving, setSaving] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const [saved, setSaved] = React.useState(false);

  React.useEffect(() => {
    fetchStorageSettings()
      .then((next) => {
        setSettings(next);
        setDriver(next.driver);
        setSource(next.source ?? 'uri');
        setSecretName(next.secretName ?? '');
        setInstance(
          next.instance ? instanceValue(next.instance.namespace, next.instance.name) : ''
        );
      })
      .catch((reason: Error) => setError(reason.message))
      .finally(() => setLoading(false));
  }, []);

  const save = async () => {
    setSaving(true);
    setError(null);
    setSaved(false);
    const selected = instance.split('/');
    try {
      await saveStorageSettings({
        driver,
        ...(driver === 'postgres' && {
          source,
          uri: source === 'uri' ? uri : undefined,
          secretName: source === 'secret' ? secretName : undefined,
          instanceNamespace: source === 'instance' ? selected[0] : undefined,
          instanceName: source === 'instance' ? selected[1] : undefined,
        }),
      });
      setSaved(true);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : 'Storage update failed.');
    } finally {
      setSaving(false);
    }
  };

  const postgresReady =
    source === 'uri'
      ? uri.trim() !== ''
      : source === 'secret'
        ? secretName !== ''
        : instance !== '';

  return h(
    PluginThemeProvider,
    { cacheKey: 'plugin-audit-settings', nonce: cssNonce },
    h(
      Box,
      { sx: { p: 3, maxWidth: 860 } },
      h(Typography, { variant: 'h5', sx: { fontWeight: 600, mb: 1 } }, 'Audit Log storage'),
      h(
        Typography,
        { variant: 'body2', color: 'text.secondary', sx: { mb: 3 } },
        'Choose where audit events are stored. Switching does not copy rows between stores. Events still retained by OpenEverest are replayed into the selected store, so familiar historical events can appear again.'
      ),
      loading
        ? h(CircularProgress, { size: 24 })
        : h(
            Paper,
            { variant: 'outlined', sx: { p: 3 } },
            error ? h(Alert, { severity: 'error', sx: { mb: 2 } }, error) : null,
            saved
              ? h(
                  Alert,
                  { severity: 'success', sx: { mb: 2 } },
                  'Storage updated. The plugin is restarting and will reconnect automatically.'
                )
              : null,
            !settings?.canConfigure
              ? h(
                  Alert,
                  { severity: 'info', sx: { mb: 2 } },
                  'You can inspect the storage configuration, but your role cannot update the audit credentials.'
                )
              : null,
            h(
              FormControl,
              { disabled: !settings?.canConfigure || saving },
              h(
                RadioGroup,
                {
                  value: driver,
                  onChange: (event: { target: { value: StorageDriver } }) =>
                    setDriver(event.target.value),
                },
                h(FormControlLabel, {
                  value: 'sqlite',
                  control: h(Radio, null),
                  label: 'SQLite (managed PVC)',
                }),
                h(FormControlLabel, {
                  value: 'postgres',
                  control: h(Radio, null),
                  label: 'PostgreSQL',
                })
              )
            ),
            driver === 'postgres'
              ? h(
                  Stack,
                  { spacing: 2, sx: { mt: 2 } },
                  h(
                    FormControl,
                    { disabled: !settings?.canConfigure || saving },
                    h(
                      RadioGroup,
                      {
                        value: source,
                        onChange: (event: { target: { value: StorageSource } }) =>
                          setSource(event.target.value),
                      },
                      h(FormControlLabel, {
                        value: 'uri',
                        control: h(Radio, null),
                        label: 'Connection URI',
                      }),
                      h(FormControlLabel, {
                        value: 'secret',
                        control: h(Radio, null),
                        label: 'Existing Secret',
                      }),
                      h(FormControlLabel, {
                        value: 'instance',
                        control: h(Radio, null),
                        label: 'OpenEverest PostgreSQL instance',
                      })
                    )
                  ),
                  source === 'uri'
                    ? h(TextField, {
                        label: 'PostgreSQL URI',
                        type: 'password',
                        value: uri,
                        onChange: (event: { target: { value: string } }) =>
                          setURI(event.target.value),
                        placeholder: 'postgres://audit:password@host:5432/audit?sslmode=require',
                        disabled: !settings?.canConfigure || saving,
                        fullWidth: true,
                        helperText:
                          'The URI is validated and stored in a Kubernetes Secret. It is not returned to the browser.',
                      })
                    : null,
                  source === 'secret'
                    ? h(Autocomplete, {
                        freeSolo: true,
                        options: settings?.secrets ?? [],
                        value: secretName,
                        disabled: !settings?.canConfigure || saving,
                        onChange: (_event: unknown, value: string | null) =>
                          setSecretName(value ?? ''),
                        onInputChange: (
                          _event: unknown,
                          value: string,
                          reason: 'input' | 'reset' | 'clear'
                        ) => {
                          if (reason !== 'reset') setSecretName(value);
                        },
                        renderInput: (params: object) =>
                          h(TextField, {
                            ...params,
                            label: 'Secret',
                            helperText:
                              'Select or enter a Secret in the plugin namespace that contains an uri key.',
                          }),
                      })
                    : null,
                  source === 'instance'
                    ? h(
                        FormControl,
                        { fullWidth: true, disabled: !settings?.canConfigure || saving },
                        h(InputLabel, { id: 'audit-postgres-instance' }, 'Instance'),
                        h(
                          Select,
                          {
                            labelId: 'audit-postgres-instance',
                            label: 'Instance',
                            value: instance,
                            onChange: (event: { target: { value: string } }) =>
                              setInstance(event.target.value),
                          },
                          ...(settings?.instances ?? []).map((option) =>
                            h(
                              MenuItem,
                              {
                                key: instanceValue(option.namespace, option.name),
                                value: instanceValue(option.namespace, option.name),
                                disabled: !option.ready,
                              },
                              `${option.namespace} / ${option.name}${option.ready ? '' : ' (not ready)'}`
                            )
                          )
                        )
                      )
                    : null
                )
              : null,
            h(
              Button,
              {
                variant: 'contained',
                sx: { mt: 3 },
                disabled:
                  !settings?.canConfigure ||
                  saving ||
                  (driver === 'postgres' && !postgresReady),
                onClick: save,
              },
              saving ? 'Saving…' : 'Save storage'
            )
          )
    )
  );
};
