package com.clivm.verifylab;

import android.app.Activity;
import android.os.Build;
import android.os.Bundle;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.KeyEvent;
import android.view.View;
import android.view.ViewGroup;
import android.view.inputmethod.EditorInfo;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.Switch;
import android.widget.TextView;
import android.window.OnBackInvokedCallback;
import android.window.OnBackInvokedDispatcher;

import java.util.Locale;

public final class MainActivity extends Activity {
    private static final int ROW_HEIGHT_PX = 110;
    private static final int[] ITEM_IDS = {
        R.id.item_01, R.id.item_02, R.id.item_03, R.id.item_04,
        R.id.item_05, R.id.item_06, R.id.item_07, R.id.item_08,
        R.id.item_09, R.id.item_10, R.id.item_11, R.id.item_12,
        R.id.item_13, R.id.item_14, R.id.item_15, R.id.item_16
    };

    private LabDatabase database;
    private int counter, selected;
    private EditText task;
    private Switch dark;
    private ViewGroup page;
    private View modal;
    private Runnable unregisterBack;
    private LabColors colors;

    @Override protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        setContentView(R.layout.main);
        database = new LabDatabase(this);
        page = findViewById(R.id.page);
        modal = findViewById(R.id.modal);
        task = findViewById(R.id.input_task);
        dark = findViewById(R.id.switch_dark);
        Switch sync = findViewById(R.id.switch_sync);

        findViewById(R.id.btn_inc1).setOnClickListener(v -> count(counter + 1, "+1"));
        findViewById(R.id.btn_inc5).setOnClickListener(v -> count(counter + 5, "+5"));
        findViewById(R.id.btn_zero).setOnClickListener(v -> count(0, "Zero"));
        text(R.id.tv_counter, getString(R.string.counter, counter));

        task.setShowSoftInputOnFocus(false);
        task.setOnClickListener(v -> log("Focused task name"));
        task.setOnEditorActionListener((v, action, event) -> {
            if (event == null) {
                if (action != EditorInfo.IME_ACTION_DONE) return false;
            } else {
                if (event.getKeyCode() != KeyEvent.KEYCODE_ENTER) return false;
                if (event.getAction() != KeyEvent.ACTION_DOWN || event.getRepeatCount() != 0) return true;
            }
            submit();
            return true;
        });
        findViewById(R.id.btn_submit).setOnClickListener(v -> submit());
        refreshTasks();

        dark.setOnCheckedChangeListener((v, checked) -> {
            applyTheme();
            log("Dark Theme " + (checked ? "on" : "off"));
        });
        sync.setOnCheckedChangeListener((v, checked) -> log("Auto Sync " + (checked ? "on" : "off")));
        findViewById(R.id.btn_inspector).setOnClickListener(v -> showInspector());
        findViewById(R.id.btn_close_inspector).setOnClickListener(v -> dismissInspector(false));

        createRows();
        selected = database.selected();
        applyTheme();
        log("Ready");
    }

    private void text(int viewId, String value) {
        TextView view = findViewById(viewId);
        view.setText(value);
    }

    private void log(String message) {
        text(R.id.tv_last_action, getString(R.string.last_action, message));
    }

    private void count(int value, String label) {
        counter = value;
        text(R.id.tv_counter, getString(R.string.counter, value));
        log("Tap " + label + " -> Counter=" + value);
    }

    private void submit() {
        String title = task.getText().toString().trim();
        if (title.isEmpty()) {
            log("Enter a task name");
            return;
        }
        database.addTask(title);
        task.setText("");
        refreshTasks();
        log("Added " + title);
    }

    private void refreshTasks() {
        long count = database.taskCount();
        text(R.id.tv_tasks_summary, count == 0 ? "Tasks: 0" : getString(R.string.tasks, count, database.latestTask()));
    }

    private static String itemName(int index) {
        return index == 0 ? "None" : String.format(Locale.ROOT, "Item #%02d", index);
    }

    private void createRows() {
        LinearLayout rows = findViewById(R.id.rows);
        String[] names = getResources().getStringArray(R.array.items);
        for (int i = 0; i < ITEM_IDS.length; i++) {
            int number = i + 1;
            TextView row = new TextView(this);
            row.setId(ITEM_IDS[i]);
            row.setText(itemName(number) + " • " + names[i]);
            row.setTextSize(TypedValue.COMPLEX_UNIT_PX, Math.min(48, 15 * getResources().getDisplayMetrics().density));
            row.setGravity(Gravity.CENTER_VERTICAL);
            row.setPadding(24, 0, 24, 0);
            row.setFocusable(true);
            row.setOnClickListener(v -> {
                database.setSelected(number);
                selected = number;
                refreshSelection();
                log("Tap " + itemName(number));
            });
            rows.addView(row, ViewGroup.LayoutParams.MATCH_PARENT, ROW_HEIGHT_PX);
        }
        findViewById(R.id.scroll_list).setOnScrollChangeListener((v, x, y, oldX, oldY) -> {
            if (y / ROW_HEIGHT_PX != oldY / ROW_HEIGHT_PX) {
                log("Scroll to " + itemName(1 + y / ROW_HEIGHT_PX));
            }
        });
    }

    private void refreshSelection() {
        text(R.id.tv_selected, getString(R.string.selected, itemName(selected)));
        for (int i = 0; i < ITEM_IDS.length; i++) {
            colors.styleRow(findViewById(ITEM_IDS[i]), i + 1 == selected, i % 2 == 0);
        }
    }

    private void applyTheme() {
        colors = new LabColors(this, dark.isChecked());
        colors.apply(this);
        refreshSelection();
    }

    private void showInspector() {
        text(R.id.inspector_details, getString(R.string.inspector_details, counter, database.taskCount(),
                dark.isChecked() ? "Dark Slate" : "Light", itemName(selected)));
        page.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS);
        page.setDescendantFocusability(ViewGroup.FOCUS_BLOCK_DESCENDANTS);
        modal.setVisibility(View.VISIBLE);
        findViewById(R.id.btn_close_inspector).requestFocusFromTouch();
        if (Build.VERSION.SDK_INT >= 33) {
            OnBackInvokedCallback callback = () -> dismissInspector(true);
            OnBackInvokedDispatcher dispatcher = getOnBackInvokedDispatcher();
            dispatcher.registerOnBackInvokedCallback(OnBackInvokedDispatcher.PRIORITY_DEFAULT, callback);
            unregisterBack = () -> dispatcher.unregisterOnBackInvokedCallback(callback);
        }
        log("Opened Inspector");
    }

    private void dismissInspector(boolean back) {
        if (unregisterBack != null) {
            unregisterBack.run();
            unregisterBack = null;
        }
        modal.setVisibility(View.GONE);
        page.setDescendantFocusability(ViewGroup.FOCUS_BEFORE_DESCENDANTS);
        page.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_AUTO);
        log(back ? "Back dismissed Inspector" : "Closed Inspector");
    }

    @SuppressWarnings("deprecation") // Legacy key dispatch on API 26–32.
    @Override public void onBackPressed() {
        if (modal.getVisibility() == View.VISIBLE) {
            dismissInspector(true);
        } else {
            super.onBackPressed();
        }
    }

    @Override protected void onDestroy() {
        if (unregisterBack != null) unregisterBack.run();
        database.close();
        super.onDestroy();
    }
}
