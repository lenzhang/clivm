#!/system/bin/sh
set -e
for key in window_animation_scale transition_animation_scale animator_duration_scale; do
    settings put global "$key" 0.0
done
