package com.clivm.verifylab;

import android.content.ContentValues;
import android.content.Context;
import android.database.Cursor;
import android.database.DatabaseUtils;
import android.database.sqlite.SQLiteDatabase;
import android.database.sqlite.SQLiteOpenHelper;

final class LabDatabase extends SQLiteOpenHelper {
    LabDatabase(Context context) {
        super(context, "verifylab.db", null, 1);
    }

    @Override public void onCreate(SQLiteDatabase db) {
        db.execSQL("CREATE TABLE tasks(id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT, created_ms INTEGER)");
        db.execSQL("CREATE TABLE app_state(k TEXT PRIMARY KEY, v TEXT)");
    }

    @Override public void onUpgrade(SQLiteDatabase db, int oldVersion, int newVersion) {
        throw new IllegalStateException("No database migration from " + oldVersion + " to " + newVersion);
    }

    void addTask(String title) {
        ContentValues task = new ContentValues();
        task.put("title", title);
        task.put("created_ms", System.currentTimeMillis());
        getWritableDatabase().insertOrThrow("tasks", null, task);
    }

    long taskCount() {
        return DatabaseUtils.queryNumEntries(getReadableDatabase(), "tasks");
    }

    String latestTask() {
        try (Cursor c = getReadableDatabase().rawQuery("SELECT title FROM tasks ORDER BY id DESC LIMIT 1", null)) {
            return c.moveToFirst() ? c.getString(0) : "";
        }
    }

    void setSelected(int item) {
        getWritableDatabase().execSQL("INSERT OR REPLACE INTO app_state(k, v) VALUES ('selected_item', ?)",
                new Object[]{Integer.toString(item)});
    }

    int selected() {
        try (Cursor c = getReadableDatabase().rawQuery("SELECT v FROM app_state WHERE k='selected_item'", null)) {
            return c.moveToFirst() ? c.getInt(0) : 0;
        }
    }
}
