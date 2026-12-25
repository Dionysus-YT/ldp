package com.obdataorch.jdbcprobe;

import java.io.ByteArrayOutputStream;
import java.io.PrintStream;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Proxy;
import java.nio.charset.StandardCharsets;
import java.sql.Connection;
import java.sql.DatabaseMetaData;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.SQLException;

/** 使用合成 JDBC 接口验证单类及各模式完整分类大目录，不访问数据库或加载驱动。 */
public final class ConnectionProbeObjectCatalogTest {
    private static final int COUNT = 10000;
    private static final String[] TYPES = { "TABLE", "VIEW", "FUNCTION", "PROCEDURE", "SEQUENCE" };
    private static final String[] ORACLE_GROUP = { "FUNCTION", "PROCEDURE", "PACKAGE", "TYPE" };

    public static void main(String[] args) throws Exception {
        for (String mode : new String[] { "MYSQL", "ORACLE" }) {
            String[] types = "ORACLE".equals(mode) ? new String[] { "TABLE", "VIEW", "FUNCTION", "PROCEDURE", "PACKAGE", "TRIGGER", "SYNONYM", "PUBLIC_SYNONYM", "TYPE", "SEQUENCE" } : TYPES;
            for (String type : types) verify(query(mode, type, false), type, false);
            String combined = query(mode, "ALL", false);
            for (String type : types) verify(combined, type, true);
            String fallback = query(mode, "ALL", true);
            for (String type : types) verify(fallback, type, true);
        }
        verifyBudget();
    }

    private static void verifyBudget() throws Exception {
        Class<?> rowsClass = Class.forName("com.obdataorch.jdbcprobe.ConnectionProbe$CatalogRows");
        Constructor<?> constructor = rowsClass.getDeclaredConstructor();
        constructor.setAccessible(true);
        Object rows = constructor.newInstance();
        Method add = rowsClass.getDeclaredMethod("add", String.class, String.class);
        add.setAccessible(true);
        String prefix = new String(new char[240]).replace('\0', 'x');
        for (int index = 0; index < 100000; index++) {
            try { add.invoke(rows, prefix + index, ""); }
            catch (InvocationTargetException exception) {
                if (exception.getCause().getClass().getSimpleName().equals("CatalogBudgetExceeded")) return;
                throw exception;
            }
        }
        throw new AssertionError("字节预算超限未失败");
    }

    private static void verify(String output, String type, boolean combined) {
        if (!output.contains("\"" + type + "_9999\"") || output.contains("\"truncated\":true") || output.contains("\"unavailable\":true")) {
            throw new AssertionError("大目录缺失尾部对象：" + type + "/" + combined);
        }
        int count = 0, offset = 0;
        while ((offset = output.indexOf("\"" + type + "_", offset)) >= 0) { count++; offset++; }
        if (count != COUNT) throw new AssertionError("对象数量错误：" + count);
    }

    private static String query(String mode, String type, boolean rejectCombined) throws Exception {
        Class<?> inputClass = Class.forName("com.obdataorch.jdbcprobe.ConnectionProbe$ProbeInput");
        Constructor<?> constructor = inputClass.getDeclaredConstructor(int.class, byte[].class, int.class,
                byte[].class, byte[].class, byte[].class, byte[].class, byte[].class, byte[].class);
        constructor.setAccessible(true);
        Object input = constructor.newInstance(4, bytes("synthetic.invalid"), 2883, bytes("synthetic_user"),
                bytes("synthetic_password"), bytes(mode), bytes("synthetic_db"), bytes(type), bytes(""));
        int[] calls = { 0 };
        DatabaseMetaData metadata = (DatabaseMetaData) Proxy.newProxyInstance(ConnectionProbeObjectCatalogTest.class.getClassLoader(),
                new Class<?>[] { DatabaseMetaData.class }, (proxy, method, args) -> {
                    if ("getSearchStringEscape".equals(method.getName())) return "\\";
                    if ("getTables".equals(method.getName())) {
                        calls[0]++;
                        String[] tableTypes = (String[]) args[3];
                        if (rejectCombined && tableTypes.length > 1) throw new SQLException();
                        return rows(false, tableTypes);
                    }
                    if ("getFunctions".equals(method.getName()) || "getProcedures".equals(method.getName())) {
                        if ("ORACLE".equals(mode)) throw new AssertionError("Oracle 例程仍依赖驱动 LIKE 和混合过程目录");
                        calls[0]++;
                        return rows(false, "getFunctions".equals(method.getName()) ? "FUNCTION" : "PROCEDURE");
                    }
                    throw new AssertionError("未授权元数据方法：" + method.getName());
                });
        Connection connection = (Connection) Proxy.newProxyInstance(ConnectionProbeObjectCatalogTest.class.getClassLoader(),
                new Class<?>[] { Connection.class }, (proxy, method, args) -> {
                    if ("getMetaData".equals(method.getName())) return metadata;
                    if (!"prepareStatement".equals(method.getName())) throw new AssertionError("未授权连接方法");
                    String sql = (String) args[0];
                    if (!sql.contains("?")) throw new AssertionError("对象查询未绑定数据库");
                    String resultType = sql.contains("SEQUENCES") ? "SEQUENCE" : sql.contains("'PACKAGE'") ? "PACKAGE"
                            : sql.contains("'TYPE'") ? "TYPE" : sql.contains("'FUNCTION'") ? "FUNCTION"
                            : sql.contains("'PROCEDURE'") ? "PROCEDURE" : sql.contains("ALL_TRIGGERS") ? "TRIGGER"
                            : sql.contains("TABLE_OWNER") ? "PUBLIC_SYNONYM" : "SYNONYM";
                    return Proxy.newProxyInstance(ConnectionProbeObjectCatalogTest.class.getClassLoader(), new Class<?>[] { PreparedStatement.class },
                            (statement, operation, values) -> {
                                if ("executeQuery".equals(operation.getName())) {
                                    calls[0]++;
                                    if (sql.contains("OBJECT_TYPE IN")) {
                                        if (rejectCombined) throw new SQLException();
                                        return rows(true, ORACLE_GROUP);
                                    }
                                    return rows(false, resultType);
                                }
                                if ("setString".equals(operation.getName()) && (!Integer.valueOf(1).equals(values[0]) || !"synthetic_db".equals(values[1]))) throw new AssertionError("Schema 绑定不正确");
                                if ("setString".equals(operation.getName()) || "setQueryTimeout".equals(operation.getName()) || "close".equals(operation.getName())) return null;
                                throw new AssertionError("未授权语句方法");
                            });
                });
        Method print = ConnectionProbe.class.getDeclaredMethod("printCatalogSuccess", Connection.class, inputClass);
        print.setAccessible(true);
        ByteArrayOutputStream output = new ByteArrayOutputStream();
        PrintStream previous = System.out;
        try {
            System.setOut(new PrintStream(output, true, "UTF-8"));
            print.invoke(null, connection, input);
        } finally { System.setOut(previous); }
        if ("ALL".equals(type)) {
            int expectedCalls = "ORACLE".equals(mode) ? (rejectCombined ? 12 : 6) : (rejectCombined ? 6 : 4);
            if (calls[0] != expectedCalls) throw new AssertionError(mode + " 目录查询次数：" + calls[0]);
        }
        return output.toString("UTF-8");
    }

    private static ResultSet rows(boolean typedDictionary, String... types) {
        int[] position = { -1 };
        return (ResultSet) Proxy.newProxyInstance(ConnectionProbeObjectCatalogTest.class.getClassLoader(), new Class<?>[] { ResultSet.class },
                (proxy, method, args) -> {
                    if ("next".equals(method.getName())) return ++position[0] < COUNT * types.length;
                    if ("close".equals(method.getName())) return null;
                    if ("getString".equals(method.getName())) {
                        Object column = args[0];
                        String type = types[position[0] / COUNT];
                        String name = type + "_" + position[0] % COUNT;
                        if (typedDictionary) {
                            if (Integer.valueOf(1).equals(column)) return "synthetic_db";
                            if (Integer.valueOf(2).equals(column)) return type;
                            if (Integer.valueOf(3).equals(column)) return name;
                            throw new AssertionError("未授权字典列：" + column);
                        }
                        if (column instanceof Integer || column.toString().endsWith("_NAME")) return name;
                        if ("TABLE_TYPE".equals(column)) return type;
                        return "synthetic_db";
                    }
                    throw new AssertionError("未授权结果集方法");
                });
    }

    private static byte[] bytes(String value) { return value.getBytes(StandardCharsets.UTF_8); }
}
