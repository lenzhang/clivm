package com.clivm.verifylab;

import android.app.Activity;
import android.content.res.ColorStateList;
import android.graphics.Color;
import android.graphics.drawable.GradientDrawable;
import android.graphics.drawable.RippleDrawable;
import android.os.Build;
import android.view.View;
import android.view.WindowInsetsController;
import android.widget.EditText;
import android.widget.Switch;
import android.widget.TextView;

final class LabColors {
    private final boolean dark;
    private final float density;
    private final int surface, ink, muted, accent, tint, field;

    LabColors(Activity activity, boolean dark) {
        this.dark = dark;
        density = activity.getResources().getDisplayMetrics().density;
        surface = dark ? 0xFF1D2B42 : Color.WHITE;
        ink = dark ? 0xFFF3F7FF : 0xFF11213D;
        muted = dark ? 0xFFB3C4DE : 0xFF516580;
        accent = dark ? 0xFF9DBFFF : 0xFF174DCB;
        tint = dark ? 0xFF293F65 : 0xFFE5EEFF;
        field = dark ? 0xFF132138 : 0xFFF2F6FC;
    }

    private GradientDrawable rounded(int color, int radius) {
        GradientDrawable shape = new GradientDrawable();
        shape.setColor(color);
        shape.setCornerRadius(radius * density);
        return shape;
    }

    private void action(TextView view, int background, int foreground) {
        view.setBackground(new RippleDrawable(ColorStateList.valueOf(0x5534C6FF), rounded(background, 11), null));
        view.setTextColor(foreground);
    }

    void styleRow(TextView row, boolean selected, boolean striped) {
        row.setSelected(selected);
        action(row, selected ? 0xFF195CE0 : striped ? field : surface, selected ? Color.WHITE : ink);
    }

    void apply(Activity activity) {
        View root = activity.findViewById(R.id.root);
        root.setBackgroundColor(dark ? 0xFF0E182A : 0xFFEFF3FA);
        if (Build.VERSION.SDK_INT >= 35) {
            int light = WindowInsetsController.APPEARANCE_LIGHT_STATUS_BARS
                    | WindowInsetsController.APPEARANCE_LIGHT_NAVIGATION_BARS;
            root.post(() -> {
                WindowInsetsController controller = root.getWindowInsetsController();
                if (controller != null) controller.setSystemBarsAppearance(dark ? 0 : light, light);
            });
        }

        for (int id : new int[]{R.id.count_card, R.id.task_card, R.id.list_card, R.id.inspector_card}) {
            activity.findViewById(id).setBackground(rounded(surface, 18));
        }
        for (int id : new int[]{R.id.tv_header, R.id.tv_counter, R.id.inspector_title, R.id.inspector_details,
                R.id.tv_tasks_summary, R.id.list_title, R.id.tv_selected}) {
            TextView label = activity.findViewById(id);
            boolean secondary = id == R.id.tv_tasks_summary || id == R.id.list_title;
            label.setTextColor(id == R.id.tv_selected ? accent : secondary ? muted : ink);
        }
        TextView hud = activity.findViewById(R.id.tv_last_action);
        hud.setBackground(rounded(dark ? 0xFF103C3E : 0xFFD6F6ED, 12));
        hud.setTextColor(dark ? 0xFF7FF7D4 : 0xFF07654E);
        GradientDrawable dot = rounded(dark ? 0xFF42EBC0 : 0xFF009C75, 5);
        dot.setSize(Math.round(9 * density), Math.round(9 * density));
        hud.setCompoundDrawablesRelativeWithIntrinsicBounds(dot, null, null, null);

        EditText input = activity.findViewById(R.id.input_task);
        input.setBackground(rounded(field, 10));
        input.setTextColor(ink);
        input.setHintTextColor(muted);
        for (int id : new int[]{R.id.btn_inc1, R.id.btn_inc5, R.id.btn_submit,
                R.id.btn_inspector, R.id.btn_close_inspector}) {
            action(activity.findViewById(id), 0xFF2057DB, Color.WHITE);
        }
        action(activity.findViewById(R.id.btn_zero), tint, accent);

        int[][] states = {{android.R.attr.state_checked}, {}};
        for (int id : new int[]{R.id.switch_dark, R.id.switch_sync}) {
            Switch toggle = activity.findViewById(id);
            toggle.setBackground(rounded(surface, 16));
            toggle.setTextColor(ink);
            toggle.setThumbTintList(new ColorStateList(states, new int[]{accent, muted}));
            toggle.setTrackTintList(new ColorStateList(states, new int[]{0xFF759DF0, 0xFF91A0B8}));
        }
    }
}
