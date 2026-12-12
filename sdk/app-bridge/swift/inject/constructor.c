extern void clivm_autoinject_init(void);

__attribute__((constructor))
static void start_clivm_debug_bridge(void) {
    clivm_autoinject_init();
}
