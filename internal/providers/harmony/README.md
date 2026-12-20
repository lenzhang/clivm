# DevEco Emulator

Use a DevEco build supporting `-instancePath` and `-noWindow`. Configure the
SDK and accept the emulator license when preparing the host. Supply the
emulator name in Config.Name and the stopped instance directory as
InstanceSpec.TemplateDir. Choose a separate APFS work directory.

DiscoverTools accepts explicit binary paths, otherwise searches the DevEco
Studio bundle and PATH. DEVECO_HOME and DEVECO_SDK_HOME can override the
default installation roots. Target may be empty for an allocated loopback
port, or an explicit loopback or emulator serial with a valid port.

After Create and Start, construct the adapter with
`harmony.HDC{Path: handle.Metadata["hdc"], Target: handle.ControlEndpoint}`.
Every command selects this target. Debug sandbox export requires a running
debug-signed bundle. Launch uses EntryAbility. For other entry points, start
the app through the image's own setup.

Provide Config.VerifyGuest to reset guest-specific network connections and
verify a graphics canary. clivmd accepts one fresh screenshot that is not a
single flat colour, so a static home screen passes. Without that callback
the restore barrier reports a failure. Pause, resume and memory checkpoints
are unsupported.
