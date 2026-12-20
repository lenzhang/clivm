#!/bin/sh
# Installs the CLIVM guest helper in a macOS guest and keeps the session
# usable without a person: no sleep, screen saver, lock or update prompts.
# clivm template prepare runs it as root over SSH:
#
#   setup.sh SEED_DIR USER [TIME_ZONE]
#
# SEED_DIR holds clivm-macos-helper and, optionally, a password file used
# to turn the screen lock off. TIME_ZONE is the host's, such as
# Asia/Singapore. The script can run again on a prepared guest.
set -eu

seed=$1
user=$2
zone=${3:-}
uid=$(id -u "$user")
# The ninth field of the password entry is the home directory.
home=$(id -P "$user" | cut -d: -f9)
test -d "$home"
helper=/usr/local/bin/clivm-macos-helper
as_user() { launchctl asuser "$uid" sudo -u "$user" "$@"; }

install -d -o root -g wheel -m 755 /usr/local/bin
install -o root -g wheel -m 755 "$seed/clivm-macos-helper" "$helper"

# The helper serves the host from the user's login session. Accessibility,
# input and screen capture only work there.
cat > /Library/LaunchAgents/com.clivm.macos-helper.plist <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.clivm.macos-helper</string>
  <key>ProgramArguments</key>
  <array><string>$helper</string><string>serve</string><string>--vsock-port</string><string>7733</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>LimitLoadToSessionType</key><string>Aqua</string>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardErrorPath</key><string>$home/Library/Logs/clivm-macos-helper.log</string>
</dict>
</plist>
EOF

# Setting the clock and renewing the DHCP lease need root. Only the user's
# helper may ask.
cat > /Library/LaunchDaemons/com.clivm.privileged.plist <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.clivm.privileged</string>
  <key>ProgramArguments</key>
  <array><string>$helper</string><string>privileged</string><string>--socket</string><string>/var/run/clivm/privileged.sock</string><string>--uid</string><string>$uid</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>/var/log/clivm-privileged.log</string>
</dict>
</plist>
EOF
chown root:wheel /Library/LaunchAgents/com.clivm.macos-helper.plist /Library/LaunchDaemons/com.clivm.privileged.plist
chmod 644 /Library/LaunchAgents/com.clivm.macos-helper.plist /Library/LaunchDaemons/com.clivm.privileged.plist

# SSH can answer before automatic login reaches the desktop. The agent
# can only start in the user's GUI session.
for _ in $(seq 1 120); do
  [ "$(stat -f %Su /dev/console)" = "$user" ] && break
  sleep 1
done

launchctl bootout system/com.clivm.privileged 2>/dev/null || true
launchctl bootstrap system /Library/LaunchDaemons/com.clivm.privileged.plist
launchctl bootout "gui/$uid/com.clivm.macos-helper" 2>/dev/null || true
launchctl bootstrap "gui/$uid" /Library/LaunchAgents/com.clivm.macos-helper.plist || echo "the helper starts at the next login" >&2

# Never sleep, dim, start the screen saver or lock.
pmset -a sleep 0 displaysleep 0 disksleep 0 powernap 0 2>/dev/null || pmset -a sleep 0 displaysleep 0
as_user defaults -currentHost write com.apple.screensaver idleTime -int 0 || true
if [ -s "$seed/password" ]; then
  as_user sysadminctl -screenLock off -password "$(cat "$seed/password")" 2>/dev/null || true
  rm -f "$seed/password"
fi

# No update downloads, installs or prompts in a test machine.
softwareupdate --schedule off >/dev/null 2>&1 || true
for key in AutomaticCheckEnabled AutomaticDownload CriticalUpdateInstall ConfigDataInstall AutomaticallyInstallMacOSUpdates; do
  defaults write /Library/Preferences/com.apple.SoftwareUpdate "$key" -bool false
done
defaults write /Library/Preferences/com.apple.commerce AutoUpdate -bool false

# The host's time zone, so the menu bar clock in screenshots and the dates
# an app shows read as they do on the host. Without location services the
# guest would keep Cupertino's.
case $zone in
  "" | *..*) ;;
  *)
    if [ -f "/var/db/timezone/zoneinfo/$zone" ]; then
      ln -sf "/var/db/timezone/zoneinfo/$zone" /etc/localtime
      defaults write /Library/Preferences/com.apple.timezone.auto Active -bool false
    fi
    ;;
esac

# Spotlight indexing would use the CPU after every clone boots.
mdutil -a -i off >/dev/null 2>&1 || true

# Desktop widgets (Calendar, Weather asking for location, Photos) would
# share the screen with the app under test.
as_user defaults write com.apple.WindowManager StandardHideWidgets -int 1 || true
as_user defaults write com.apple.WindowManager StageManagerHideWidgets -int 1 || true

# A click on the wallpaper would sweep every window aside to show the
# desktop, so a stray tap would hide the app under test. Hot corners,
# such as Quick Note at the bottom right, would open when a tap or swipe
# reaches the screen's edge.
as_user defaults write com.apple.WindowManager EnableStandardClickToShowDesktop -bool false || true
for corner in tl tr bl br; do
  as_user defaults write com.apple.dock "wvous-$corner-corner" -int 1 || true
  as_user defaults write com.apple.dock "wvous-$corner-modifier" -int 0 || true
done

# Start each session with no windows restored from the template.
as_user defaults write com.apple.loginwindow TALLogoutSavesState -bool false || true
as_user defaults write NSGlobalDomain NSQuitAlwaysKeepsWindows -bool false || true

"$helper" --version
